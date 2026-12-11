// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// maxGeminiStop gemini `stopSequences` 的条数上限（官方契约 ≤ 5）。
//
// **不复用 `maxChatStop`**（=4）：那个 4 是 chat 的 `StopConfiguration.maxItems`，
// 拿 chat 的上限去截 gemini 会静默少发一条（spec §11-10）。
const maxGeminiStop = 5

// messToGeminiRequest 客户端 Anthropic Messages 请求 → Gemini
// GenerateContentRequest（spec resp-mess-to-gemini §4.4，T3-2）。
//
// 与 `chatToGeminiRequest`/`respToGeminiRequest` 同构：发射面全部由
// `gemini_req.go` 的 `geminiReqBuilder` 承担，本文件只有 mess 源的逐字段映射。
//
// 关键取舍（逐条在 spec §4.4 表里有出处）：
//   - `system`（字符串 / 块数组）→ `systemInstruction`（`\n` 折叠）；非 text 块计
//     `system_block`；
//   - `messages[]` 的 user 轮：text / image（`source{base64|url|file}`）/ document
//     （**只有** `source.type=="text"` 降级为文本）/ tool_result（回配表同 resp 源）；
//   - assistant 轮：text → model 轮；`thinking`/`redacted_thinking` **不回放**（计
//     `thinking_replay`/`redacted_thinking`；`signature` 不单独计，同 mess_chat_req
//     口径）；`tool_use` → `functionCall` 且 id→name 记入回配表；
//   - `top_k` **不写**（§11-6 有意分叉）并计数；`stop_sequences` 钳 **5** 条；
//   - `thinking.budget_tokens` **直传**（不经 `effortForBudget` 量化，§11-11），钳制
//     走 `geminiClampBudget`（与 effort 路径同一条算式，§4.5）；
//   - 无载体顶层参数按 §4.2.2 的 mess 表计数（表外键**不计数**）。
func messToGeminiRequest(body []byte) ([]byte, error) {
	root, err := parseRoot(body)
	if err != nil {
		return nil, err
	}
	s := &geminiMessSource{
		dir: domain.ProtocolConvertMessToGemini,
		b: newGeminiReq(domain.ProtocolConvertMessToGemini,
			root.Get("model").String(), root.Get("stream").Type == gjson.True),
		callNames: map[string]string{},
		callUsed:  map[string]bool{},
	}
	s.mapTop(root)
	s.mapMessages(s.msgs)
	return s.b.finish(), nil
}

// geminiMessSource mess 源 → gemini 请求映射的有状态上下文。
type geminiMessSource struct {
	dir domain.ProtocolConvert
	b   *geminiReqBuilder
	// msgs 顶层 `messages` 数组（mapTop 的单次遍历顺手摘出，避免再扫一遍）。
	msgs gjson.Result
	// callNames tool_use id → 函数名；callUsed 已回配过（重复结果 → 计孤儿）。
	callNames map[string]string
	callUsed  map[string]bool
}

// mapTop mess 顶层参数 → generationConfig / tools / toolConfig，同一次遍历摘出
// `messages`（单次 `ForEach` 分派，理由同 chat/resp 源）。
func (s *geminiMessSource) mapTop(root gjson.Result) {
	cfg := s.b.config()
	var (
		maxOut, temperature, topP string
		maxOutN                   int64 // budget 基数（与写出值同源）
		sys, tools, toolChoice    gjson.Result
		thinking, outputConfig    gjson.Result
		stop                      gjson.Result
	)
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "model", "stream":
			// 调用方已读（决定 URL 里的模型与动作）。
		case "messages":
			s.msgs = v
		case "system":
			sys = v
		case "max_tokens":
			maxOut, maxOutN = rawNumber(v), gjsonNumInt(v)
		case "temperature":
			temperature = rawNumber(v)
		case "top_p":
			topP = rawNumber(v)
		case "top_k":
			// gemini 的 topK 在矩阵里是真载体，但 T2b 的 `top_k→` 路径与上游版本
			// 绑定，本切片为三源一致**有意分叉**并计数（§11-6）。
			if v.Type != gjson.Null && v.Exists() {
				noteReqDrop(s.dir, geminiReqDropTopK)
			}
		case "stop_sequences":
			stop = v
		case "tools":
			tools = v
		case "tool_choice":
			toolChoice = v
		case "thinking":
			thinking = v
		case "output_config":
			outputConfig = v
		default:
			if geminiReqIgnoredMess[k.Str] && v.Type != gjson.Null && v.Exists() {
				noteReqDrop(s.dir, k.Str)
			}
		}
		return true
	})
	s.mapSystem(sys)
	cfg.maxOutputTokens = maxOut
	cfg.temperature = temperature
	cfg.topP = topP
	s.mapStop(stop, cfg)
	s.mapOutputConfig(outputConfig, cfg)
	s.mapThinking(thinking, outputConfig, maxOutN)
	s.mapTools(tools)
	s.mapToolChoice(toolChoice)
}

// mapSystem 顶层 system → systemInstruction 片段（`foldSystemTexts` 口径：片段
// 按出现序以 `\n` 折叠，由 builder 的 finish 完成；空片段不写）。
//
// 非文本块（image/document/cache_control-only 块 …）在 systemInstruction 里无载体
// ⇒ 逐块计 `system_block`（与 mess_chat_req 的 noteSystemBlockDrops 同判据）。
func (s *geminiMessSource) mapSystem(sys gjson.Result) {
	if !sys.Exists() || sys.Type == gjson.Null {
		return
	}
	if sys.Type == gjson.String {
		s.b.systemTextLiteral([]byte(sys.Raw))
		return
	}
	if !sys.IsArray() {
		return
	}
	sys.ForEach(func(_, p gjson.Result) bool {
		if p.Type == gjson.String {
			s.b.systemTextLiteral([]byte(p.Raw))
			return true
		}
		if t := p.Get("text"); t.Type == gjson.String {
			s.b.systemTextLiteral([]byte(t.Raw))
			return true
		}
		noteReqDrop(s.dir, geminiReqDropSystemBlock)
		return true
	})
}

// mapStop `stop_sequences` → `generationConfig.stopSequences`（钳 5 条 +
// `stop_truncated`；非字符串元素跳过，与 messChatStop 同判据）。
func (s *geminiMessSource) mapStop(stop gjson.Result, cfg *geminiReqConfig) {
	if !stop.IsArray() {
		return
	}
	for _, it := range stop.Array() {
		if it.Type != gjson.String {
			continue
		}
		if len(cfg.stop) >= maxGeminiStop {
			// 只计一次：多出来的每一条都叫"被截断"，计数键是族键（不按条数放大）。
			noteReqDrop(s.dir, geminiReqDropStopTruncated)
			break
		}
		cfg.stop = append(cfg.stop, string(appendJSONString(nil, it.Str)))
	}
}

// mapOutputConfig `output_config.format` → responseMimeType(+responseSchema)。
//
// 只有 `{type:"json_schema",schema}` 有 gemini 载体（`chatSchemaToGemini` 单点）；
// 其余 type（`json_object` 在 mess 没有等价物、未知类型）⇒ 计 `response_format`。
func (s *geminiMessSource) mapOutputConfig(outputConfig gjson.Result, cfg *geminiReqConfig) {
	if !outputConfig.IsObject() {
		return
	}
	f := outputConfig.Get("format")
	if !f.Exists() || f.Type == gjson.Null {
		return
	}
	if f.Get("type").String() != "json_schema" {
		noteReqDrop(s.dir, geminiReqDropResponseFormat)
		return
	}
	if schema := f.Get("schema"); schema.IsObject() {
		cfg.responseMimeType = string(appendJSONString(nil, "application/json"))
		cfg.responseSchema = chatSchemaToGemini(schema, s.dir)
		return
	}
	// json_schema 缺 schema：写半个 schema 只会换上游 400 ⇒ 计 `response_format`。
	noteReqDrop(s.dir, geminiReqDropResponseFormat)
}

// mapThinking thinkingConfig 写入（**优先级唯一**，spec §4.5）：
//
//  1. thinkingOn 为假            ⇒ 不写（不计数）
//  2. 有 output_config.effort    ⇒ effort 路径（setThinkingFromEffort）
//  3. thinking.budget_tokens > 0 ⇒ 直传原始 budget（geminiClampBudget）
//  4. 其余                       ⇒ 不写
func (s *geminiMessSource) mapThinking(thinking, outputConfig gjson.Result, maxOut int64) {
	if !thinkingOn(thinking) {
		return
	}
	// effort 归一必须用 chatEffort（返 v.Str）；respChatEffort 返回带引号的 Raw，
	// 喂精确串查表恒 miss（v3-I1）。
	if outputConfig.IsObject() {
		if e := outputConfig.Get("effort"); e.Exists() && e.Type != gjson.Null {
			if effort := chatEffort(e); effort != "" {
				s.b.setThinkingFromEffort(effort, maxOut)
				return
			}
			// 档位不在白名单：客户端明确要了思考但档位我们不认 ⇒ 计一次
			// `reasoning_effort`（与 resp 源 mapReasoning 同判据，§4.4 尾行）。
			noteReqDrop(s.dir, geminiReqDropReasoningEffort)
			return
		}
	}
	if raw := gjsonNumInt(thinking.Get("budget_tokens")); raw > 0 {
		// **直传**：不经 effortForBudget 量化（那把 500 抬到 2048、5000 抬到 8192，
		// 与 thinkingBudgetFor 的 no_raise 注释相反，§11-11）。
		s.b.setThinkingRawBudget(raw, maxOut)
	}
}

// mapTools mess 的 `tools[]` → functionDeclarations。
//
// 只有 `type=="custom"`（Anthropic 的自定义工具，`input_schema` 必填）有 gemini
// declarative 载体；其余类型（`web_search_20250305` / `computer_20250124` /
// `bash_20250124` … 服务端工具）无载体 ⇒ 计 `server_tool_use`（**复用既有键**，
// §11-9：T2b 的同名键属响应面，不同桶）。
func (s *geminiMessSource) mapTools(tools gjson.Result) {
	if !tools.IsArray() {
		return
	}
	for _, t := range tools.Array() {
		name := t.Get("name").String()
		if t.Get("type").String() != "custom" || name == "" {
			noteReqDrop(s.dir, geminiReqDropServerToolUse)
			continue
		}
		if schema := t.Get("input_schema"); schema.IsObject() {
			s.b.addToolDecl(name, t.Get("description").String(), chatSchemaToGemini(schema, s.dir))
			continue
		}
		// 零参工具：`{"type":"OBJECT"}` 与 chat→mess / resp→mess / gemini→mess 的
		// emptyObjectSchema 同口径（大写 OBJECT：出向白名单只认 OpenAPI 词汇）。
		s.b.addToolDecl(name, t.Get("description").String(), []byte(`{"type":"OBJECT"}`))
	}
}

// mapToolChoice mess 的 `tool_choice` → toolConfig.functionCallingConfig。
//
// 四型：`{type:auto}`→AUTO、`{type:any}`→ANY、`{type:none}`→NONE、
// `{type:tool,name}`→ANY + allowedFunctionNames。字符串形态（非 Anthropic 规范但
// 客户端会给）按同名映射；其余形态 ⇒ `tool_choice_unsupported`。
// `disable_parallel_tool_use` 在 gemini 无载体 ⇒ 计 `parallel_tool_calls`。
func (s *geminiMessSource) mapToolChoice(tc gjson.Result) {
	if !tc.Exists() || tc.Type == gjson.Null {
		return
	}
	if tc.Get("disable_parallel_tool_use").Type == gjson.True {
		noteReqDrop(s.dir, geminiReqDropParallelToolCalls)
	}
	if tc.Type == gjson.String {
		switch tc.Str {
		case "auto":
			s.b.setToolMode("AUTO")
		case "none":
			s.b.setToolMode("NONE")
		case "required", "any":
			s.b.setToolMode("ANY")
		default:
			noteReqDrop(s.dir, geminiReqDropToolChoiceUnsupp)
		}
		return
	}
	switch tc.Get("type").String() {
	case "auto":
		s.b.setToolMode("AUTO")
	case "any":
		s.b.setToolMode("ANY")
	case "none":
		s.b.setToolMode("NONE")
	case "tool":
		if name := tc.Get("name").String(); name != "" {
			s.b.setToolMode("ANY", name)
			return
		}
		noteReqDrop(s.dir, geminiReqDropToolChoiceUnsupp)
	default:
		noteReqDrop(s.dir, geminiReqDropToolChoiceUnsupp)
	}
}

// mapMessages messages[] → contents 轮次。
func (s *geminiMessSource) mapMessages(msgs gjson.Result) {
	if !msgs.IsArray() {
		// system 折叠为空 + 无可发送消息：contents 保持空数组（gemini 会 400，
		// 但本地拒会掩盖"客户端确实什么都没发"这一事实），计一次族键。
		noteReqDrop(s.dir, geminiReqDropMessagesEmpty)
		return
	}
	empty := true
	msgs.ForEach(func(_, m gjson.Result) bool {
		empty = false
		s.mapMessage(m)
		return true
	})
	if empty {
		noteReqDrop(s.dir, geminiReqDropMessagesEmpty)
	}
}

// mapMessage 单条消息。role 语义：user → `"user"` 轮；assistant → `"model"` 轮；
// 其它（不是 Anthropic 规范角色）整条跳过——§7 的 mess 键集合里没有 `role` 键，
// 表外不计数（spec §5.3 闭集）。
func (s *geminiMessSource) mapMessage(m gjson.Result) {
	if !m.IsObject() {
		return
	}
	content := m.Get("content")
	switch m.Get("role").String() {
	case "user":
		s.b.turn(`"user"`)
		s.mapUserContent(content)
	case "assistant":
		s.b.turn(`"model"`)
		s.mapAsstContent(content)
	}
}

// mapUserContent user 轮的 content（字符串或块数组）。
//
// **两遍**：先把 tool_result 写成 functionResponse（工具结果必须紧跟 model 轮的
// functionCall，排在正文之前才不会让上游把结果当成普通文本的用户消息），再写
// text/image/document。两遍扫同一数组（不分配切片，同 mess_chat_req 的做法）。
func (s *geminiMessSource) mapUserContent(content gjson.Result) {
	if content.Type == gjson.String {
		if content.Str != "" {
			s.b.partTextRaw([]byte(content.Raw))
		}
		return
	}
	if !content.IsArray() {
		return
	}
	content.ForEach(func(_, blk gjson.Result) bool {
		if blk.Get("type").String() == "tool_result" {
			s.mapToolResult(blk)
		}
		return true
	})
	content.ForEach(func(_, blk gjson.Result) bool {
		switch blk.Get("type").String() {
		case "text":
			if t := blk.Get("text"); t.Type == gjson.String && t.Str != "" {
				s.b.partTextRaw([]byte(t.Raw))
			}
		case "image":
			s.mapImage(blk)
		case "document":
			s.mapDocument(blk)
		case "thinking":
			// user 轮里的 thinking 无意义（Anthropic 只允许 assistant 携带）。
			noteReqDrop(s.dir, geminiReqDropThinkingReplay)
		case "tool_result":
			// 已由第一遍写出。
		default:
			noteReqDrop(s.dir, geminiReqDropBlockUnknown)
		}
		return true
	})
}

// mapImage user 轮的 image 块 → inlineData（`geminiInlineImage` 单点）。
//
//	mess 源 → gemini URL 的**唯一**拼装点：`data:<media_type>;base64,<data>`
//	（`media_type` 缺省 `image/png`，同 mess_chat_req:548-551）；
//	`source.type=="url"` ⇒ 远端 URL（计 `image_url_remote`）；`file` ⇒ `image_file`；
//	未知 source 形态 ⇒ `image_source`；空 data/空 url ⇒ `image_empty`
//	（**不给** `image_data_mime`：那是 mime 判据的键，成因不同）。
func (s *geminiMessSource) mapImage(blk gjson.Result) {
	src := blk.Get("source")
	switch src.Get("type").String() {
	case "base64":
		d := src.Get("data")
		if d.Type != gjson.String || d.Str == "" {
			noteReqDrop(s.dir, geminiReqDropImageEmpty)
			return
		}
		mt := src.Get("media_type").Str
		if mt == "" {
			mt = "image/png"
		}
		geminiInlineImage(s.b, s.dir, "data:"+mt+";base64,"+d.Str)
	case "url":
		if u := src.Get("url"); u.Type == gjson.String && u.Str != "" {
			// 远端图需 Files API ⇒ 不发（`geminiInlineImage` 只认 data URL）。
			geminiInlineImage(s.b, s.dir, u.Str)
			return
		}
		noteReqDrop(s.dir, geminiReqDropImageEmpty)
	case "file":
		noteReqDrop(s.dir, geminiReqDropImageFile)
	default:
		noteReqDrop(s.dir, geminiReqDropImageSource)
	}
}

// mapDocument user 轮的 document 块：**只有** `source.type=="text"` 降级为文本
// part（字段是 `source.data`，不是 `data`——spec §4.4 点名）；其余 source
// （base64 PDF / url / content blocks / file）在 gemini 请求侧无载体 ⇒ `document`。
func (s *geminiMessSource) mapDocument(blk gjson.Result) {
	if blk.Get("source.type").String() == "text" {
		if d := blk.Get("source.data"); d.Type == gjson.String && d.Str != "" {
			s.b.partTextRaw([]byte(d.Raw))
			return
		}
	}
	noteReqDrop(s.dir, geminiReqDropDocument)
}

// mapToolResult tool_result 块 → functionResponse part。
//
// 回配表与 resp 源同一套（`callNames`/`callUsed`）：`tool_use_id` 必须由**先前**
// assistant 轮的 `tool_use` 声明过，且同一 id 只认第一个结果；否则计
// `tool_result_orphan` 且不发（gemini 按 name 回配，名字错了比缺一条更糟）。
func (s *geminiMessSource) mapToolResult(blk gjson.Result) {
	id := blk.Get("tool_use_id").String()
	name, ok := s.callNames[id]
	if id == "" || !ok || s.callUsed[id] {
		noteReqDrop(s.dir, geminiReqDropToolResultOrphan)
		return
	}
	s.callUsed[id] = true
	s.b.partFunctionResponse(name, messToolResultResponse(s.dir, blk))
}

// messToolResultResponse tool_result → functionResponse.response 的 JSON 对象文本。
//
//	content 字符串        → {"result":"…"}（is_error ⇒ {"error":"…"}）
//	content 块数组        → text 块按出现序拼接（非 text 块计 `tool_result_block`）
//	content 缺失/其它形态 → {"result":""}
func messToolResultResponse(dir domain.ProtocolConvert, blk gjson.Result) string {
	text, nBlock := "", 0
	c := blk.Get("content")
	switch {
	case c.Type == gjson.String:
		text = c.Str
	case c.IsArray():
		for _, b := range c.Array() {
			if t := b.Get("text"); b.Get("type").String() == "text" && t.Type == gjson.String {
				text += t.Str
				continue
			}
			nBlock++
		}
	}
	for i := 0; i < nBlock; i++ {
		noteReqDrop(dir, geminiReqDropToolResultBlock)
	}
	key := "result"
	if blk.Get("is_error").Type == gjson.True {
		key = "error"
	}
	buf := make([]byte, 0, len(text)+16)
	buf = append(buf, '{')
	buf = appendJSONString(buf, key)
	buf = append(buf, ':')
	buf = appendJSONString(buf, text)
	return string(append(buf, '}'))
}

// mapAsstContent assistant 轮的 content（字符串或块数组）：文本 → `model` 轮的
// text part；tool_use → functionCall 并登记回配表；thinking/redacted_thinking
// **不回放**（builder 无 thought 原语，`thought:true` 合法性 UNVERIFIED）。
func (s *geminiMessSource) mapAsstContent(content gjson.Result) {
	if content.Type == gjson.String {
		if content.Str != "" {
			s.b.partTextRaw([]byte(content.Raw))
		}
		return
	}
	if !content.IsArray() {
		return
	}
	content.ForEach(func(_, blk gjson.Result) bool {
		switch blk.Get("type").String() {
		case "text":
			if t := blk.Get("text"); t.Type == gjson.String && t.Str != "" {
				s.b.partTextRaw([]byte(t.Raw))
			}
		case "thinking":
			// signature 不单独计（它是 Anthropic 的完整性凭据，gemini 侧本就没有
			// 承载位；同 mess_chat_req:413 口径）。
			noteReqDrop(s.dir, geminiReqDropThinkingReplay)
		case "redacted_thinking":
			noteReqDrop(s.dir, geminiReqDropRedactedThinking)
		case "tool_use":
			s.mapToolUse(blk)
		case "image":
			// assistant 轮的图片是模型输出，gemini 请求侧没有"输入图片"以外的载体。
			noteReqDrop(s.dir, geminiReqDropAsstImage)
		case "document":
			noteReqDrop(s.dir, geminiReqDropDocument)
		default:
			noteReqDrop(s.dir, geminiReqDropBlockUnknown)
		}
		return true
	})
}

// mapToolUse assistant 的 tool_use 块 → functionCall part，并登记 id → name。
func (s *geminiMessSource) mapToolUse(blk gjson.Result) {
	name, id := blk.Get("name").String(), blk.Get("id").String()
	if name == "" || id == "" {
		// id 空串的结果永远配不上（tool_use_id 也是空串）⇒ 一并丢掉：让「声明了
		// 什么」与回配判据完全一致（同 mess_chat_req:428-432）。
		noteReqDrop(s.dir, geminiReqDropToolResultOrphan)
		return
	}
	// `input` 是对象 ⇒ functionCall.args 就是它；缺失/null ⇒ `{}`；非对象
	// （字符串等）⇒ `{}` + 计 tool_arguments_nonjson（不能把字符串塞进 Struct）。
	args := "{}"
	switch in := blk.Get("input"); {
	case in.IsObject():
		args = in.Raw
	case in.Exists() && in.Type != gjson.Null:
		noteReqDrop(s.dir, geminiReqDropToolArgsNonJSON)
	}
	s.b.partFunctionCall(name, args)
	s.callNames[id] = name
}
