// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// geminiDir gemini_chat_* 文件里响应面/流式面的方向常量（请求面由发射器的
// `dir` 字段承担：T2a 起同一份映射遍历服务两个目标，请求面的计数方向不能再
// 写死成 gemini_to_chat）。
const geminiDir = domain.ProtocolConvertGeminiToChat

// geminiToChatRequest 客户端 Gemini GenerateContentRequest → Chat Completions
// 请求（spec gemini-client-chat §4.5；字段映射表 = matrix D4）。
//
// T2a 结构（spec §2.1）：**唯一**映射遍历在 `walkGeminiRequest`（gemini_in.go），
// 本文件只剩 chat 目标的发射器 `geminiChatSink`——输出与 T1 逐字节一致
// （`testdata/gemini/*.want` 的字节 golden 钉住，A1）。
//
// 字节级（gjson 读 + append 拼装，与仓库请求侧七方向同口径）；输出键按字母序
// 写出（frequency_penalty / max_tokens / messages / model / n / presence_penalty
// / reasoning_effort / response_format / seed / stop / temperature / tool_choice
// / tools / top_p），golden 逐字节锁住。
//
// 关键取舍（每条都在 matrix D4 有出处）：
//   - `contents[].role=model` → assistant；`functionResponse` → `role:"tool"`
//     消息（chat 的工具结果只能挂在 tool 消息里）；
//   - `functionCall` 无 id ⇒ `call_<序号>` 自造；`functionResponse` 按 name +
//     出现顺序回配（孤儿响应在 chat 侧自造 id：内容不丢）；
//   - 目标协议无载体的字段一律计数（thought / thoughtSignature /
//     executableCode / codeExecutionResult / fileData / safetySettings / topK /
//     googleSearch 家族 / responseModalities / cachedContent）——**禁止静默丢**；
//   - `candidateCount → n` 是同义映射，**不计数**（A14 钉住）；
//   - `stopSequences` 超 chat 上限 4 条时截断并计数。
func geminiToChatRequest(body []byte) ([]byte, error) {
	s := geminiChatSink{
		dir:   domain.ProtocolConvertGeminiToChat,
		model: gjson.GetBytes(body, "model"),
	}
	if err := walkGeminiRequest(body, &s); err != nil {
		return nil, err
	}
	return s.finish()
}

// geminiInline 一个可落成 chat image_url 的 inlineData part（mimeType/data 都是
// 已校验的字符串；写出时才转义，避免 mimeType 注入）。
type geminiInline struct {
	mime string
	data string
}

// geminiChatSink gemini 请求 → chat 请求的发射器（messages 数组增量拼装）。
//
// 工具调用 id 的分配与回配状态在 `ids`（gemini_in.go 的 geminiCallIDs，与 resp
// 发射器共用同一份配对语义）；本发射器的策略是"孤儿响应自造 id"——chat 上游
// 容忍任意 tool_call_id，内容不丢（resp 目标则必须丢弃 + 计数）。
type geminiChatSink struct {
	dir   domain.ProtocolConvert
	model gjson.Result

	sysTexts []string        // systemInstruction 的文本片段（首个 beginTurn 时折叠写出）
	gc       geminiGenConfig // generationConfig（finish 时统一发射）
	decls    []gjson.Result  // 扁平化的 functionDeclarations
	tcfg     geminiToolConfig

	msgs []byte // messages 数组元素拼接（不含外层 [ ]）
	n    int    // 已写出消息数（决定前导逗号）
	ids  geminiCallIDs

	// 当前轮的累积（endTurn 收尾后清空）
	assistant bool
	texts     []string
	images    []geminiInline
	toolCalls []byte
}

// --- geminiReqSink 实现 ---

func (s *geminiChatSink) systemPart(v gjson.Result) error {
	s.sysTexts = append(s.sysTexts, v.Raw)
	return nil
}

func (s *geminiChatSink) beginTurn(role string) error {
	s.assistant = role == "model"
	s.texts, s.images, s.toolCalls = nil, nil, nil
	s.flushSystem()
	return nil
}

func (s *geminiChatSink) endTurn() error {
	if s.assistant {
		s.flushAssistant()
	} else {
		s.flushUser()
	}
	s.texts, s.images, s.toolCalls = nil, nil, nil
	return nil
}

func (s *geminiChatSink) textPart(v gjson.Result) error {
	s.texts = append(s.texts, v.Raw)
	return nil
}

func (s *geminiChatSink) inlineData(mime string, data gjson.Result) error {
	if s.assistant {
		// assistant 轮的图片输出在 chat 侧无载体（matrix D4：「图片输出 =
		// chat 无载体」）。
		return s.unsupported(geminiUnsupInlineData)
	}
	if !isBase64ish(data.Str) {
		// data 必须是 base64 形态才拼得成 data URL（非 base64 不硬塞）。
		return s.unsupported(geminiUnsupInlineData)
	}
	s.images = append(s.images, geminiInline{mime: mime, data: data.Str})
	return nil
}

func (s *geminiChatSink) fileData(_, _ string) error {
	// fileData（fileUri 形态）在 chat 无载体：不猜成 URL（那会把 Google 的 file
	// URI 递给上游）。
	return s.unsupported(geminiUnsupFileData)
}

func (s *geminiChatSink) functionCall(name string, args gjson.Result) error {
	if !s.assistant {
		// user 轮里的 functionCall 是非规范形态（官方只允许出现在 model 轮）：
		// 静默丢弃会让客户端以为调用发生了，故显式计数。
		return s.unsupported(geminiUnsupFunctionCall)
	}
	fcName := geminiCallName(name)
	id := s.ids.next(fcName)
	if len(s.toolCalls) > 0 {
		s.toolCalls = append(s.toolCalls, ',')
	}
	s.toolCalls = append(s.toolCalls, `{"function":{"arguments":`...)
	s.toolCalls = append(s.toolCalls, wrapArgsString(args)...)
	s.toolCalls = append(s.toolCalls, `,"name":`...)
	s.toolCalls = append(s.toolCalls, name...) // 原始字面量（含引号）：转义不规范化
	s.toolCalls = append(s.toolCalls, `},"id":`...)
	s.toolCalls = appendJSONString(s.toolCalls, id)
	s.toolCalls = append(s.toolCalls, `,"type":"function"}`...)
	return nil
}

func (s *geminiChatSink) functionResponse(name string, response gjson.Result) error {
	if s.assistant {
		// 官方只允许 functionResponse 出现在 **user** 轮（工具结果就是下一轮
		// user 输入）。model 轮里的它是非规范形态，chat 无载体（tool 消息必须
		// 紧跟 assistant.tool_calls）⇒ 丢弃 + 计数（与 user 轮里非规范的
		// functionCall 同口径）。
		return s.unsupported(geminiUnsupFunctionResponse)
	}
	// 每遇到一个工具结果先把待发内容 flush 成 user 消息，再写 tool 消息
	// （chat 要求工具结果紧跟在 assistant 的 tool_calls 之后，顺序不能倒）。
	s.flushUser()
	fn := geminiCallName(name)
	id, ok := s.ids.match(fn)
	if !ok {
		// 孤儿响应：chat 上游容忍任意 tool_call_id ⇒ 自造一个，内容不丢。
		id = s.ids.next(fn)
	}
	s.sep()
	s.msgs = append(s.msgs, `{"content":`...)
	// chat 的 tool 消息 content 必须是字符串：Gemini 的 response 是对象/标量，
	// 序列化成紧凑 JSON 字符串（保真且无信息损失）。
	s.msgs = appendToolContent(s.msgs, response)
	s.msgs = append(s.msgs, `,"role":"tool","tool_call_id":`...)
	s.msgs = appendJSONString(s.msgs, id)
	s.msgs = append(s.msgs, '}')
	return nil
}

func (s *geminiChatSink) generationConfig(g geminiGenConfig) error {
	s.gc = g
	return nil
}

func (s *geminiChatSink) tools(decls []gjson.Result, cfg geminiToolConfig) error {
	s.decls = decls
	s.tcfg = cfg
	return nil
}

func (s *geminiChatSink) unsupported(f geminiUnsupported) error {
	noteReqDrop(s.dir, string(f))
	return nil
}

// finish 组装 chat 请求体（顶层键字母序，与 T1 逐字节一致）。
func (s *geminiChatSink) finish() ([]byte, error) {
	s.flushSystem() // 防御：无 contents 时也把 system 写出（validate 已保证非空）
	gc := s.gc.raw
	// 丢弃计数（目标 chat 无载体的 generationConfig 键）。键名/判定与 T1 逐字
	// 相同：`Exists() && Type != Null`。
	if gc.Get("topK").Exists() && gc.Get("topK").Type != gjson.Null {
		_ = s.unsupported(geminiUnsupTopK)
	}
	if gc.Get("responseModalities").Exists() && gc.Get("responseModalities").Type != gjson.Null {
		_ = s.unsupported(geminiUnsupResponseModalities)
	}
	if gc.Get("imageConfig").Exists() && gc.Get("imageConfig").Type != gjson.Null {
		_ = s.unsupported(geminiUnsupImageConfig)
	}

	first := true // 首个键无前导逗号（appendField 语义）
	out := make([]byte, 0, 256)
	out = append(out, '{')
	if v := rawNumber(gc.Get("frequencyPenalty")); v != "" {
		out = appendField(out, &first, "frequency_penalty", v)
	}
	if v := rawNumber(gc.Get("maxOutputTokens")); v != "" {
		out = appendField(out, &first, "max_tokens", v)
	}
	if !first {
		out = append(out, ',')
	}
	first = false
	out = append(out, `"messages":[`...)
	out = append(out, s.msgs...)
	out = append(out, ']')
	if s.model.Type == gjson.String {
		out = appendField(out, &first, "model", s.model.Raw)
	}
	// n ← candidateCount：同义映射，不计数（A14）。
	if v := rawNumber(gc.Get("candidateCount")); v != "" {
		out = appendField(out, &first, "n", v)
	}
	if v := rawNumber(gc.Get("presencePenalty")); v != "" {
		out = appendField(out, &first, "presence_penalty", v)
	}
	if v := rawNumber(gc.Get("thinkingConfig.thinkingBudget")); v != "" {
		if effort := geminiBudgetToEffort(v); effort != "" {
			out = appendField(out, &first, "reasoning_effort", `"`+effort+`"`)
		}
	}
	if tc := gc.Get("thinkingConfig"); tc.IsObject() {
		if it := tc.Get("includeThoughts"); it.Exists() && it.Type == gjson.True {
			// chat 请求无 includeThoughts 载体（响应是否回思考内容由上游决定）。
			_ = s.unsupported(geminiUnsupIncludeThoughts)
		}
	}
	if rf := geminiResponseFormat(gc, s.dir); rf != "" {
		out = appendField(out, &first, "response_format", rf)
	}
	if v := rawNumber(gc.Get("seed")); v != "" {
		out = appendField(out, &first, "seed", v)
	}
	if v := geminiStopSequences(gc.Get("stopSequences"), s.dir); v != "" {
		out = appendField(out, &first, "stop", v)
	}
	if v := rawNumber(gc.Get("temperature")); v != "" {
		out = appendField(out, &first, "temperature", v)
	}
	if v := geminiToolChoice(s.tcfg.raw, s.dir); v != "" {
		out = appendField(out, &first, "tool_choice", v)
	}
	if v := geminiToolsFromDecls(s.decls, s.dir); v != "" {
		out = appendField(out, &first, "tools", v)
	}
	if v := rawNumber(gc.Get("topP")); v != "" {
		out = appendField(out, &first, "top_p", v)
	}
	out = append(out, '}')
	return out, nil
}

// flushSystem systemInstruction（Content 对象）→ `{"content":…,"role":"system"}`
// 首条消息。多片段按出现序以 "\n" 折叠（模型对 system 只有一条文本通道，与
// appendSystemFold 同口径）。
func (s *geminiChatSink) flushSystem() {
	if len(s.sysTexts) == 0 {
		return
	}
	s.sep()
	s.msgs = append(s.msgs, `{"content":`...)
	s.msgs = appendJoinedTexts(s.msgs, s.sysTexts, systemFoldSep)
	s.msgs = append(s.msgs, `,"role":"system"}`...)
	s.sysTexts = nil
}

// flushAssistant assistant 轮：text 片段 → content，functionCall → tool_calls
// （同一轮里的多个调用按出现序写进同一个 tool_calls 数组）。
func (s *geminiChatSink) flushAssistant() {
	if len(s.texts) == 0 && len(s.toolCalls) == 0 {
		return
	}
	s.sep()
	s.msgs = append(s.msgs, '{')
	f := true
	if len(s.texts) > 0 {
		s.msgs = append(s.msgs, `"content":`...)
		s.msgs = appendTextOrArray(s.msgs, s.texts)
		f = false
	}
	s.msgs = appendMsgTail(s.msgs, &f, "assistant")
	if len(s.toolCalls) > 0 {
		s.msgs = append(s.msgs, `,"tool_calls":[`...)
		s.msgs = append(s.msgs, s.toolCalls...)
		s.msgs = append(s.msgs, ']')
	}
	s.msgs = append(s.msgs, '}')
}

// flushUser user 轮：文本/图片按出现序聚成一条 user 消息。
func (s *geminiChatSink) flushUser() {
	if len(s.texts) == 0 && len(s.images) == 0 {
		return
	}
	s.sep()
	s.msgs = append(s.msgs, '{')
	f := true
	s.msgs = append(s.msgs, `"content":`...)
	s.msgs = appendGeminiContentParts(s.msgs, s.texts, s.images)
	f = false
	s.msgs = appendMsgTail(s.msgs, &f, "user")
	s.msgs = append(s.msgs, '}')
	s.texts, s.images = nil, nil
}

// sep 消息间逗号。
func (s *geminiChatSink) sep() {
	if s.n > 0 {
		s.msgs = append(s.msgs, ',')
	}
	s.n++
}

// appendMsgTail 写 `,"role":"<role>"`（content 恒在 role 之前：chat 的常见
// 形态是 {"content":…,"role":…}，与既有转换器的键序一致）。
func appendMsgTail(out []byte, first *bool, role string) []byte {
	if !*first {
		out = append(out, ',')
	}
	*first = false
	out = append(out, `"role":"`...)
	out = append(out, role...)
	return append(out, '"')
}

// appendTextOrArray 单片段 → JSON 字符串；多片段 → text part 数组（保真分段，
// 不发明分隔符）。
func appendTextOrArray(out []byte, texts []string) []byte {
	if len(texts) == 1 {
		return append(out, texts[0]...)
	}
	out = append(out, '[')
	for i, t := range texts {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"text":`...)
		out = append(out, t...)
		out = append(out, `,"type":"text"}`...)
	}
	return append(out, ']')
}

// appendGeminiContentParts user 消息的 content：只有文本时按字符串/文本数组；含
// 图片时进 chat 的 content part 数组（文本在前、图片在后，保持出现序）。
func appendGeminiContentParts(out []byte, texts []string, images []geminiInline) []byte {
	if len(images) == 0 {
		if len(texts) == 0 {
			return append(out, emptyStr...)
		}
		return appendTextOrArray(out, texts)
	}
	out = append(out, '[')
	first := true
	// 文本与图片的**相对顺序**在 chat 的 part 数组里可以保留，但 Gemini 的
	// 常见形态是"文本在前、图片随后"，这里按该形态拼接（混合交错是已知有损，
	// matrix D4 未单列该形态）。
	for _, t := range texts {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, `{"text":`...)
		out = append(out, t...)
		out = append(out, `,"type":"text"}`...)
	}
	for _, in := range images {
		if !first {
			out = append(out, ',')
		}
		first = false
		out = append(out, `{"image_url":{"url":`...)
		out = appendJSONString(out, "data:"+in.mime+";base64,"+in.data)
		out = append(out, `},"type":"image_url"}`...)
	}
	return append(out, ']')
}

// isBase64ish inlineData.data 的形态门（Gemini 契约是 base64；空串也算合法，
// 由上游判内容。这里只挡明显含非法字符的输入，避免把非 base64 塞进 data URL）。
func isBase64ish(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '+', c == '/', c == '=', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// wrapArgsString functionCall.args（Struct 对象）→ chat arguments 字符串
// （JSON 紧凑序列化文本，再作为 JSON 字符串写出）。缺失/非对象 → `"{}"`。
func wrapArgsString(args gjson.Result) string {
	if !args.IsObject() {
		return `"{}"`
	}
	return marshalRaw(args)
}

// appendToolContent functionResponse.response → tool 消息 content 字符串
// （对象/字符串/数字都序列化成紧凑 JSON 文本；缺失 → ""）。
func appendToolContent(out []byte, resp gjson.Result) []byte {
	if !resp.Exists() || resp.Raw == "" {
		return append(out, emptyStr...)
	}
	return append(out, marshalRaw(resp)...)
}

// geminiResponseFormat generationConfig{responseMimeType,responseSchema,
// responseJsonSchema} → chat response_format。只在 responseMimeType=application/json
// 时有意义（官方契约：纯文本时 schema 被忽略）。
//
// 官方有两个 schema 载体：`responseSchema`（OpenAPI 子集，新）与
// `responseJsonSchema`（JSON Schema 方言，老/别名）。两者都并入 chat 的同一个
// `schema` 字段（清洗仍走 geminiSchemaJSON 的唯一实现）。
//
// **无 schema 时必须退回 `{"type":"json_object"}`**：`{"type":"json_schema"}` 缺
// 必填 `schema` 是非法 response_format（本仓自己的校验就拒，上游同样 400）——
// 只在客户端说了「我要 JSON，但没给 schema」时出现，是最常见的一种用法
// （P6 评审 #5）。
func geminiResponseFormat(gc gjson.Result, dir domain.ProtocolConvert) string {
	if gc.Get("responseMimeType").Str != "application/json" {
		return ""
	}
	primary := gc.Get("responseSchema")
	alt := gc.Get("responseJsonSchema")
	schema := primary
	switch {
	case schema.IsObject():
		// 两个载体同时出现：responseSchema 优先，另一份无载体 ⇒ 计数。
		if alt.Exists() && alt.Type != gjson.Null {
			noteReqDrop(dir, string(geminiUnsupResponseJsonSchema))
		}
	case alt.IsObject():
		schema = alt
	default:
		if alt.Exists() && alt.Type != gjson.Null {
			// 连 JSON Schema 对象都不是（如 `true`/字符串）：无法承载 ⇒ 计数。
			noteReqDrop(dir, string(geminiUnsupResponseJsonSchema))
		}
		return `{"type":"json_object"}`
	}
	return `{"json_schema":{"name":"response","schema":` + string(geminiSchemaJSON(schema, dir)) + `},"type":"json_schema"}`
}

// geminiSchemaJSON Gemini 的 OpenAPI 子集 schema → chat 的 JSON Schema。
//
// 两者不是同一个 schema 语言：Gemini 用 OpenAPI 词汇（type 大写）且允许
// `$ref`/`propertyNames` 等 chat/上游不接受的关键字。唯一实现（工具参数与
// responseSchema 共用，禁止各写一份）按 AI Studio 白名单递归重建，白名单外的
// 键丢弃并计数。键名前缀用中性的 `schema.`：本函数同时服务工具参数 schema 与
// 响应 schema，写成 `responseSchema.<key>` 会让工具参数的丢弃看起来像响应面的
// （P6 评审 #8a）。计数键只能取**固定清单**里的值或 `schema.other`，不得拼客户端
// 字符串（P7b 评审 Critical，见 schemaDroppedFields）。
//
// `dir` 是**计数方向**（spec T2a §2.5：schema 清洗被两个请求发射器复用，方向
// 必须由调用方给，不能写死 gemini_to_chat）。
func geminiSchemaJSON(v gjson.Result, dir domain.ProtocolConvert) []byte {
	var out []byte
	out = appendGeminiSchema(out, v, dir)
	return out
}

// schemaDroppedFields 已知的「白名单外」schema 关键字 → 计数键（**固定清单**，
// 逐键计数、数量有界）。清单外的**任意**键（客户端可控字符串）一律折进
// `schema.other`。
//
// 为什么不能拼 `"schema."+key`（P7b 评审 Critical）：`key` 是客户端可控字符串，
// 拼出来的计数键会让 `dropCounters`（包级 `sync.Map`，**永不回收**）与
// `cmd/server` 的 `dropSeen` WARN 去重表随请求字节无界增长——实测 575 KiB 的
// 一条请求（`tools[].functionDeclarations[].parameters` 塞 5 万未知关键字）就能
// 造 5 万个常驻条目（堆 +8 MiB）+ 5 万条 WARN；body 上限 64 MiB ⇒ 单请求可造
// ~900 MiB 常驻，只能靠重启回收。与 `toolItemDropFields` 同一条纪律：**计数键
// 必须是固定事件值**（dropsink.go 顶部「用可比较的事件值而不是拼接字符串」）。
var schemaDroppedFields = map[string]string{
	"$ref":                  "schema.$ref",
	"$defs":                 "schema.$defs",
	"$id":                   "schema.$id",
	"$schema":               "schema.$schema",
	"$comment":              "schema.$comment",
	"additionalProperties":  "schema.additionalProperties",
	"propertyNames":         "schema.propertyNames",
	"patternProperties":     "schema.patternProperties",
	"unevaluatedProperties": "schema.unevaluatedProperties",
	"unevaluatedItems":      "schema.unevaluatedItems",
	"contains":              "schema.contains",
	"prefixItems":           "schema.prefixItems",
	"oneOf":                 "schema.oneOf",
	"allOf":                 "schema.allOf",
	"not":                   "schema.not",
	"const":                 "schema.const",
	"examples":              "schema.examples",
	"readOnly":              "schema.readOnly",
	"writeOnly":             "schema.writeOnly",
	"deprecated":            "schema.deprecated",
	"discriminator":         "schema.discriminator",
}

// schemaDropField 白名单外关键字 → 计数键（未知键折进固定键 `schema.other`）。
func schemaDropField(key string) string {
	if f, ok := schemaDroppedFields[key]; ok {
		return f
	}
	return schemaOtherDropField
}

// schemaOtherDropField 客户端自造 schema 关键字的**唯一**落点（固定常量）。
const schemaOtherDropField = "schema.other"

// schemaKeepKeys AI Studio 接受的 schema 关键字白名单（spec §5.6）。
var schemaKeepKeys = map[string]bool{
	"type": true, "format": true, "description": true, "title": true,
	"nullable": true, "enum": true, "default": true, "items": true,
	"properties": true, "required": true, "minItems": true, "maxItems": true,
	"minimum": true, "maximum": true, "anyOf": true, "propertyOrdering": true,
}

// appendGeminiSchema 递归重建 schema 对象。`type` 值小写化（OpenAPI 的 STRING
// → JSON Schema 的 string）；properties 的值递归、其余值原样透传。`dir` 只用于
// 丢弃计数的方向（见 geminiSchemaJSON）。
func appendGeminiSchema(out []byte, v gjson.Result, dir domain.ProtocolConvert) []byte {
	if !v.IsObject() {
		return append(out, "{}"...)
	}
	out = append(out, '{')
	first := true
	v.ForEach(func(k, val gjson.Result) bool {
		key := k.Str
		if !schemaKeepKeys[key] {
			// 键必须是固定事件值：客户端可控字符串不得进计数键（见
			// schemaDroppedFields 的注释）。
			noteReqDrop(dir, schemaDropField(key))
			return true
		}
		switch key {
		case "type":
			if val.Type != gjson.String {
				return true
			}
			if !first {
				out = append(out, ',')
			}
			first = false
			out = append(out, `"type":`...)
			out = appendJSONString(out, lowerASCII(val.Str))
		case "properties":
			if !val.IsObject() {
				return true
			}
			if !first {
				out = append(out, ',')
			}
			first = false
			out = append(out, `"properties":{`...)
			pFirst := true
			val.ForEach(func(pk, pv gjson.Result) bool {
				if !pFirst {
					out = append(out, ',')
				}
				pFirst = false
				out = append(out, pk.Raw...)
				out = append(out, ':')
				out = appendGeminiSchema(out, pv, dir)
				return true
			})
			out = append(out, '}')
		case "items":
			if !first {
				out = append(out, ',')
			}
			first = false
			out = append(out, `"items":`...)
			if val.IsArray() {
				out = append(out, '[')
				for i, it := range val.Array() {
					if i > 0 {
						out = append(out, ',')
					}
					out = appendGeminiSchema(out, it, dir)
				}
				out = append(out, ']')
			} else {
				out = appendGeminiSchema(out, val, dir)
			}
		case "anyOf":
			if !val.IsArray() {
				return true
			}
			if !first {
				out = append(out, ',')
			}
			first = false
			out = append(out, `"anyOf":[`...)
			for i, it := range val.Array() {
				if i > 0 {
					out = append(out, ',')
				}
				out = appendGeminiSchema(out, it, dir)
			}
			out = append(out, ']')
		default:
			if !first {
				out = append(out, ',')
			}
			first = false
			out = append(out, k.Raw...)
			out = append(out, ':')
			out = append(out, val.Raw...)
		}
		return true
	})
	return append(out, '}')
}

// lowerASCII 仅用于 schema 的 type 值（OpenAPI 大写 → JSON Schema 小写）。
func lowerASCII(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// rawNumber 取 JSON 数字的原始文本（非 Number → ""，调用方据此省略字段）。
func rawNumber(v gjson.Result) string {
	if v.Type != gjson.Number {
		return ""
	}
	return v.Raw
}

// geminiBudgetToEffort thinkingBudget → chat reasoning_effort 档位（spec §5.7
// 的唯一口径：≤0→minimal、≤1024→low、≤8192→medium、否则 high；档位是有损
// 表达，具体预算值不回传）。
func geminiBudgetToEffort(raw string) string {
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return ""
	}
	switch {
	case n <= 0:
		return "minimal"
	case n <= 1024:
		return "low"
	case n <= 8192:
		return "medium"
	default:
		return "high"
	}
}

// geminiStopSequences stopSequences → chat stop（上限 4；超出截断 + 计数）。
func geminiStopSequences(seq gjson.Result, dir domain.ProtocolConvert) string {
	if !seq.IsArray() {
		return ""
	}
	items := seq.Array()
	if len(items) == 0 {
		return ""
	}
	if len(items) > maxChatStop {
		noteReqDrop(dir, string(geminiUnsupStopTruncated))
		items = items[:maxChatStop]
	}
	out := make([]byte, 0, 16)
	out = append(out, '[')
	for i, it := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, it.Raw...)
	}
	return string(append(out, ']'))
}

// geminiToolChoice toolConfig.functionCallingConfig.mode → chat tool_choice。
// AUTO→"auto"、NONE→"none"、ANY→"required"（有且仅有一个允许函数名时收窄成
// 具体函数，语义比 required 更贴近客户端意图）。MODE_UNSPECIFIED/缺失 → 省略。
func geminiToolChoice(toolConfig gjson.Result, _ domain.ProtocolConvert) string {
	fc := toolConfig.Get("functionCallingConfig")
	if !fc.IsObject() {
		return ""
	}
	switch fc.Get("mode").Str {
	case "AUTO":
		return `"auto"`
	case "NONE":
		return `"none"`
	case "ANY":
		if names := fc.Get("allowedFunctionNames"); names.IsArray() && len(names.Array()) == 1 {
			return `{"function":{"name":` + names.Array()[0].Raw + `},"type":"function"}`
		}
		return `"required"`
	}
	return ""
}

// geminiToolsFromDecls 扁平化的 functionDeclarations → chat tools[]（flat：
// 每个声明一条 `{"function":{…},"type":"function"}`）。
//
// 宿主工具（googleSearch 家族 / urlContext / codeExecution）的丢弃计数在**遍历
// 层**（walkGeminiTools，所有目标协议同口径），不在发射器里。
func geminiToolsFromDecls(decls []gjson.Result, dir domain.ProtocolConvert) string {
	if len(decls) == 0 {
		return ""
	}
	out := make([]byte, 0, 128)
	for _, d := range decls {
		fn := make([]byte, 0, 64)
		fnFirst := true
		fn = append(fn, '{')
		if desc := d.Get("description"); desc.Type == gjson.String {
			fn = appendField(fn, &fnFirst, "description", desc.Raw)
		}
		fn = appendField(fn, &fnFirst, "name", d.Get("name").Raw)
		if params := d.Get("parameters"); params.IsObject() {
			fn = appendField(fn, &fnFirst, "parameters", string(geminiSchemaJSON(params, dir)))
		}
		fn = append(fn, '}')
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"function":`...)
		out = append(out, fn...)
		out = append(out, `,"type":"function"}`...)
	}
	return "[" + string(out) + "]"
}
