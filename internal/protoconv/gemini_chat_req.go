// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// geminiDir 本文件所有丢弃计数的方向常量（请求面；响应面在
// gemini_chat_resp.go / gemini_chat_stream.go 用同一方向值 + noteRespDrop）。
const geminiDir = domain.ProtocolConvertGeminiToChat

// geminiToChatRequest 客户端 Gemini GenerateContentRequest → Chat Completions
// 请求（spec gemini-client-chat §4.5；字段映射表 = matrix D4）。
//
// 字节级（gjson 读 + append 拼装，与仓库请求侧六方向同口径）；输出键按字母序
// 写出（frequency_penalty / max_tokens / messages / model / n / presence_penalty
// / reasoning_effort / response_format / seed / stop / temperature / tool_choice
// / tools / top_p），golden 逐字节锁住。
//
// 关键取舍（每条都在 matrix D4 有出处）：
//   - `contents[].role=model` → assistant；`functionResponse` → `role:"tool"`
//     消息（chat 的工具结果只能挂在 tool 消息里）；
//   - `functionCall` 无 id ⇒ `call_<序号>` 自造；`functionResponse` 按 name +
//     出现顺序回配；
//   - 目标协议无载体的字段一律 `noteReqDrop`（thought / thoughtSignature /
//     executableCode / codeExecutionResult / fileData / safetySettings / topK /
//     googleSearch 家族 / responseModalities / cachedContent）——**禁止静默丢**；
//   - `candidateCount → n` 是同义映射，**不计数**（A14 钉住）；
//   - `stopSequences` 超 chat 上限 4 条时截断并计数。
func geminiToChatRequest(body []byte) ([]byte, error) {
	if err := validateGeminiRequest(body); err != nil {
		return nil, err
	}
	root := gjson.ParseBytes(body)
	gc := root.Get("generationConfig")
	b := geminiReqBuilder{pending: map[string][]string{}}
	if si := root.Get("systemInstruction"); si.IsObject() {
		b.appendSystem(si)
	}
	root.Get("contents").ForEach(func(_, c gjson.Result) bool {
		b.appendContent(c)
		return true
	})
	// 丢弃计数在拼装**之后**统一结算（part 遍历只记布尔/计数，避免热路径拼串）。
	if gc.Get("topK").Exists() && gc.Get("topK").Type != gjson.Null {
		noteReqDrop(geminiDir, "topK")
	}
	root.ForEach(func(k, v gjson.Result) bool {
		switch {
		case gjsonKeyEq(k, "safetySettings"):
			noteReqDrop(geminiDir, "safetySettings")
		case gjsonKeyEq(k, "cachedContent"):
			noteReqDrop(geminiDir, "cachedContent")
		}
		return true
	})
	if gc.Get("responseModalities").Exists() && gc.Get("responseModalities").Type != gjson.Null {
		noteReqDrop(geminiDir, "responseModalities")
	}
	if gc.Get("imageConfig").Exists() && gc.Get("imageConfig").Type != gjson.Null {
		noteReqDrop(geminiDir, "imageConfig")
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
	out = append(out, b.msgs...)
	out = append(out, ']')
	if m := root.Get("model"); m.Type == gjson.String {
		out = appendField(out, &first, "model", m.Raw)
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
			noteReqDrop(geminiDir, "includeThoughts")
		}
	}
	if rf := geminiResponseFormat(gc); rf != "" {
		out = appendField(out, &first, "response_format", rf)
	}
	if v := rawNumber(gc.Get("seed")); v != "" {
		out = appendField(out, &first, "seed", v)
	}
	if v := geminiStopSequences(gc.Get("stopSequences")); v != "" {
		out = appendField(out, &first, "stop", v)
	}
	if v := rawNumber(gc.Get("temperature")); v != "" {
		out = appendField(out, &first, "temperature", v)
	}
	if v := geminiToolChoice(root.Get("toolConfig")); v != "" {
		out = appendField(out, &first, "tool_choice", v)
	}
	if v := geminiTools(root.Get("tools")); v != "" {
		out = appendField(out, &first, "tools", v)
	}
	if v := rawNumber(gc.Get("topP")); v != "" {
		out = appendField(out, &first, "top_p", v)
	}
	out = append(out, '}')
	return out, nil
}

// geminiReqBuilder messages 数组的增量拼装器（每请求一个；零 map 遍历顺序问题）。
//
// 工具调用 id 的分配与回配是**同一份状态**：`functionCall` 按出现序分配
// `call_<n>` 入队（键 = 函数名），`functionResponse` 按同名的 FIFO 出队——
// 这就是 matrix D4 的「name + 出现顺序回配」唯一实现。
type geminiReqBuilder struct {
	msgs    []byte              // messages 数组元素拼接（不含外层 [ ]）
	n       int                 // 已写出消息数（决定前导逗号）
	callSeq int                 // functionCall 已分配 id 数（call_<n>，1-based）
	pending map[string][]string // 函数名 → 待回配的 call id 队列
}

// appendSystem systemInstruction（Content 对象）→ `{"content":…,"role":"system"}`
// 首条消息。多片段按出现序以 "\n" 折叠（模型对 system 只有一条文本通道，
// 与 appendSystemFold 同口径）。
func (b *geminiReqBuilder) appendSystem(si gjson.Result) {
	var texts []string
	si.Get("parts").ForEach(func(_, p gjson.Result) bool {
		if t := p.Get("text"); t.Type == gjson.String {
			texts = append(texts, t.Raw)
		}
		return true
	})
	if len(texts) == 0 {
		return
	}
	b.sep()
	b.msgs = append(b.msgs, `{"content":`...)
	b.msgs = appendJoinedTexts(b.msgs, texts, systemFoldSep)
	b.msgs = append(b.msgs, `,"role":"system"}`...)
}

// appendContent 一轮 contents → 一条或多条 chat 消息。
func (b *geminiReqBuilder) appendContent(c gjson.Result) {
	assistant := c.Get("role").Str == "model"
	parts := c.Get("parts")
	if assistant {
		b.appendAssistant(parts)
		return
	}
	b.appendUserParts(parts)
}

// appendAssistant assistant 轮：text 片段 → content，functionCall → tool_calls
// （同一轮里的多个调用按出现序写进同一个 tool_calls 数组）。
func (b *geminiReqBuilder) appendAssistant(parts gjson.Result) {
	var (
		texts     []string
		toolCalls []byte
	)
	parts.ForEach(func(_, p gjson.Result) bool {
		b.notePartAnnotations(p)
		switch {
		case p.Get("text").Type == gjson.String:
			texts = append(texts, p.Get("text").Raw)
		case p.Get("inlineData").IsObject():
			// assistant 轮的图片输出在 chat 侧无载体（matrix D4：「图片输出 =
			// chat 无载体」）。
			noteReqDrop(geminiDir, "inlineData")
		case p.Get("functionResponse").IsObject():
			// 官方只允许 functionResponse 出现在 **user** 轮（工具结果就是下一轮
			// user 输入）。model 轮里的它是非规范形态，chat 无载体（tool 消息必须
			// 紧跟 assistant.tool_calls）⇒ 丢弃 + 计数，不许静默丢（§5.10；与 user
			// 轮里非规范的 functionCall 同口径）。
			noteReqDrop(geminiDir, "functionResponse")
		case p.Get("functionCall").IsObject():
			fc := p.Get("functionCall")
			id := b.nextCallID(fc.Get("name").Str)
			if len(toolCalls) > 0 {
				toolCalls = append(toolCalls, ',')
			}
			toolCalls = append(toolCalls, `{"function":{"arguments":`...)
			toolCalls = append(toolCalls, wrapArgsString(fc.Get("args"))...)
			toolCalls = append(toolCalls, `,"name":`...)
			toolCalls = append(toolCalls, fc.Get("name").Raw...)
			toolCalls = append(toolCalls, `},"id":`...)
			toolCalls = appendJSONString(toolCalls, id)
			toolCalls = append(toolCalls, `,"type":"function"}`...)
		case p.Get("fileData").IsObject():
			noteReqDrop(geminiDir, "fileData")
		case p.Get("executableCode").IsObject():
			noteReqDrop(geminiDir, "executableCode")
		case p.Get("codeExecutionResult").IsObject():
			noteReqDrop(geminiDir, "codeExecutionResult")
		}
		return true
	})
	if len(texts) == 0 && len(toolCalls) == 0 {
		return
	}
	b.sep()
	b.msgs = append(b.msgs, '{')
	f := true
	if len(texts) > 0 {
		b.msgs = append(b.msgs, `"content":`...)
		b.msgs = appendTextOrArray(b.msgs, texts)
		f = false
	}
	b.msgs = appendMsgTail(b.msgs, &f, "assistant")
	if len(toolCalls) > 0 {
		b.msgs = append(b.msgs, `,"tool_calls":[`...)
		b.msgs = append(b.msgs, toolCalls...)
		b.msgs = append(b.msgs, ']')
	}
	b.msgs = append(b.msgs, '}')
}

// appendUserParts user 轮：文本/图片按出现序聚成一条 user 消息；每遇到
// `functionResponse` 先把待发内容 flush 成 user 消息，再写一条 tool 消息
// （chat 要求工具结果紧跟在 assistant 的 tool_calls 之后，顺序不能倒）。
func (b *geminiReqBuilder) appendUserParts(parts gjson.Result) {
	var (
		texts  []string
		images []gjson.Result // inlineData part（写出时才转义，避免 mimeType 注入）
	)
	flush := func() {
		if len(texts) == 0 && len(images) == 0 {
			return
		}
		b.sep()
		b.msgs = append(b.msgs, '{')
		f := true
		b.msgs = append(b.msgs, `"content":`...)
		b.msgs = appendGeminiContentParts(b.msgs, texts, images)
		f = false
		b.msgs = appendMsgTail(b.msgs, &f, "user")
		b.msgs = append(b.msgs, '}')
		texts, images = nil, nil
	}
	parts.ForEach(func(_, p gjson.Result) bool {
		b.notePartAnnotations(p)
		switch {
		case p.Get("text").Type == gjson.String:
			texts = append(texts, p.Get("text").Raw)
		case p.Get("inlineData").IsObject():
			in := p.Get("inlineData")
			if geminiInlineDataOK(in) {
				images = append(images, in)
			} else {
				noteReqDrop(geminiDir, "inlineData")
			}
		case p.Get("functionResponse").IsObject():
			flush()
			b.appendFunctionResponse(p.Get("functionResponse"))
		case p.Get("functionCall").IsObject():
			// user 轮里的 functionCall 是非规范形态（官方只允许出现在 model 轮）：
			// 静默丢弃会让客户端以为调用发生了，故显式计数。
			noteReqDrop(geminiDir, "functionCall")
		case p.Get("fileData").IsObject():
			noteReqDrop(geminiDir, "fileData")
		case p.Get("executableCode").IsObject():
			noteReqDrop(geminiDir, "executableCode")
		case p.Get("codeExecutionResult").IsObject():
			noteReqDrop(geminiDir, "codeExecutionResult")
		}
		return true
	})
	flush()
}

// appendFunctionResponse functionResponse part → `role:"tool"` 消息（call id 按
// 函数名 + 出现顺序回配；孤儿响应自造一个 id，不静默丢内容）。
func (b *geminiReqBuilder) appendFunctionResponse(fr gjson.Result) {
	name := fr.Get("name").Str
	id, ok := b.matchCallID(name)
	if !ok {
		id = b.nextCallID(name)
	}
	b.sep()
	b.msgs = append(b.msgs, `{"content":`...)
	// chat 的 tool 消息 content 必须是字符串：Gemini 的 response 是对象/标量，
	// 序列化成紧凑 JSON 字符串（保真且无信息损失）。
	b.msgs = appendToolContent(b.msgs, fr.Get("response"))
	b.msgs = append(b.msgs, `,"role":"tool","tool_call_id":`...)
	b.msgs = appendJSONString(b.msgs, id)
	b.msgs = append(b.msgs, '}')
}

// notePartAnnotations 单个 part 上的注解键：thought / thoughtSignature。
// 两者在 chat 目标都无载体（matrix D4：thought 丢弃 + 计数；thoughtSignature
// 与账号绑定，跨账号透传必 400 ⇒ 丢弃 + 计数）。
func (b *geminiReqBuilder) notePartAnnotations(p gjson.Result) {
	if t := p.Get("thought"); t.Exists() && t.Type == gjson.True {
		noteReqDrop(geminiDir, "parts_thought")
	}
	if s := p.Get("thoughtSignature"); s.Exists() && s.Type != gjson.Null {
		noteReqDrop(geminiDir, "thoughtSignature")
	}
	// mediaResolution / videoMetadata 是官方 Part 上的**注解**键（分辨率/视频
	// 时间轴），chat 无载体：不计数就是静默丢（§5.10）。它们不影响 part 的联合
	// 合法性（gemini_in.go 的 validateGeminiPart 只要求至少有一个内容键）。
	if p.Get("mediaResolution").Exists() {
		noteReqDrop(geminiDir, "mediaResolution")
	}
	if p.Get("videoMetadata").Exists() {
		noteReqDrop(geminiDir, "videoMetadata")
	}
}

// nextCallID 分配一个新的 `call_<n>` 并登记到同名队列（供 functionResponse 回配）。
func (b *geminiReqBuilder) nextCallID(name string) string {
	b.callSeq++
	id := "call_" + strconv.Itoa(b.callSeq)
	b.pending[name] = append(b.pending[name], id)
	return id
}

// matchCallID 按函数名取最早一个未回配的 call id。
func (b *geminiReqBuilder) matchCallID(name string) (string, bool) {
	q := b.pending[name]
	if len(q) == 0 {
		return "", false
	}
	b.pending[name] = q[1:]
	return q[0], true
}

// sep 消息间逗号。
func (b *geminiReqBuilder) sep() {
	if b.n > 0 {
		b.msgs = append(b.msgs, ',')
	}
	b.n++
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

// appendContentParts user 消息的 content：只有文本时按字符串/文本数组；含图片
// 时进 chat 的 content part 数组（文本在前、图片在后，保持出现序）。
func appendGeminiContentParts(out []byte, texts []string, images []gjson.Result) []byte {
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
		out = appendJSONString(out, "data:"+in.Get("mimeType").Str+";base64,"+in.Get("data").Str)
		out = append(out, `},"type":"image_url"}`...)
	}
	return append(out, ']')
}

// geminiInlineDataOK inlineData 能否落成 chat 的 image_url data URL
// （mimeType/data 必须是字符串，data 必须是 base64 形态）。
func geminiInlineDataOK(in gjson.Result) bool {
	if in.Get("mimeType").Type != gjson.String || in.Get("data").Type != gjson.String {
		return false
	}
	return isBase64ish(in.Get("data").Str)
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
func geminiResponseFormat(gc gjson.Result) string {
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
			noteReqDrop(geminiDir, "responseJsonSchema")
		}
	case alt.IsObject():
		schema = alt
	default:
		if alt.Exists() && alt.Type != gjson.Null {
			// 连 JSON Schema 对象都不是（如 `true`/字符串）：无法承载 ⇒ 计数。
			noteReqDrop(geminiDir, "responseJsonSchema")
		}
		return `{"type":"json_object"}`
	}
	return `{"json_schema":{"name":"response","schema":` + string(geminiSchemaJSON(schema)) + `},"type":"json_schema"}`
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
func geminiSchemaJSON(v gjson.Result) []byte {
	var out []byte
	out = appendGeminiSchema(out, v)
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
// → JSON Schema 的 string）；properties 的值递归、其余值原样透传。
func appendGeminiSchema(out []byte, v gjson.Result) []byte {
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
			noteReqDrop(geminiDir, schemaDropField(key))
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
				out = appendGeminiSchema(out, pv)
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
					out = appendGeminiSchema(out, it)
				}
				out = append(out, ']')
			} else {
				out = appendGeminiSchema(out, val)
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
				out = appendGeminiSchema(out, it)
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
func geminiStopSequences(seq gjson.Result) string {
	if !seq.IsArray() {
		return ""
	}
	items := seq.Array()
	if len(items) == 0 {
		return ""
	}
	if len(items) > maxChatStop {
		noteReqDrop(geminiDir, "stop_truncated")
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
func geminiToolChoice(toolConfig gjson.Result) string {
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

// geminiTools tools[] → chat tools[]（flat：每个 functionDeclarations 成员一条
// `{"function":{…},"type":"function"}`）。Gemini 独占的宿主工具（googleSearch
// 家族 / urlContext / codeExecution）在 chat 无载体 ⇒ 丢弃 + 计数（matrix D4：
// 语义不可对齐，默认丢弃）。
func geminiTools(tools gjson.Result) string {
	if !tools.IsArray() {
		return ""
	}
	out := make([]byte, 0, 128)
	n := 0
	for _, t := range tools.Array() {
		if !t.IsObject() {
			continue
		}
		switch {
		case t.Get("googleSearch").Exists():
			noteReqDrop(geminiDir, "googleSearch")
		case t.Get("googleSearchRetrieval").Exists():
			noteReqDrop(geminiDir, "googleSearchRetrieval")
		case t.Get("urlContext").Exists():
			noteReqDrop(geminiDir, "urlContext")
		case t.Get("codeExecution").Exists():
			noteReqDrop(geminiDir, "codeExecution")
		}
		fds := t.Get("functionDeclarations")
		if !fds.IsArray() {
			continue
		}
		for _, d := range fds.Array() {
			if !d.IsObject() || d.Get("name").Type != gjson.String {
				continue
			}
			fn := make([]byte, 0, 64)
			fnFirst := true
			fn = append(fn, '{')
			if desc := d.Get("description"); desc.Type == gjson.String {
				fn = appendField(fn, &fnFirst, "description", desc.Raw)
			}
			fn = appendField(fn, &fnFirst, "name", d.Get("name").Raw)
			if params := d.Get("parameters"); params.IsObject() {
				fn = appendField(fn, &fnFirst, "parameters", string(geminiSchemaJSON(params)))
			}
			fn = append(fn, '}')
			if n > 0 {
				out = append(out, ',')
			}
			n++
			out = append(out, `{"function":`...)
			out = append(out, fn...)
			out = append(out, `,"type":"function"}`...)
		}
	}
	if n == 0 {
		return ""
	}
	return "[" + string(out) + "]"
}
