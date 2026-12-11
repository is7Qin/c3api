// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"fmt"
	"slices"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// chatToGeminiRequest 客户端 Chat Completions 请求 → Gemini
// GenerateContentRequest（spec chat-to-gemini §4.4）。
//
// 发射面全部由 `gemini_req.go` 的 `geminiReqBuilder` 承担（三个 gemini 上游方向
// 共用同一份构造器）；本文件只有 chat 源的**逐字段映射**：读 chat 顶层参数 →
// 构造器 setter，读 `messages[]` → contents 轮次。
//
// 关键取舍（逐条在 §4.4 表里有出处）：
//   - system/developer → `systemInstruction.parts[]`（多段 `\n` 折叠）；空文本不写；
//   - assistant → `role:"model"`；`tool_calls[].function` → `functionCall{name,args}`
//     （`arguments` 非对象 ⇒ `{}` + 计 `tool_arguments_nonjson`）；
//   - `role=tool` → `functionResponse{name,response}`：按 `tool_call_id` 回配函数名
//     （**本文件单点**；找不到 ⇒ 计 `tool_result_orphan` 且不发）；
//   - `image_url` 只接受 4 种 `image/*` 的 data URL（剥 `data:` 前缀 → inlineData）；
//     http(s) 需 Files API ⇒ 计 `image_url_remote`；其它 mime ⇒ 计 `image_data_mime`；
//   - 目标协议无载体的顶层参数逐个计数（固定键表，**禁止**拼客户端字节）。
//
// 请求体照既有口径写 `model` + `stream`（proxy 的 reqModel / validateNonStreamBody
// 在转换之后读它们），真正出网前由传输层剥离（spec §4.3）——故本函数**不**做
// 任何「不要 model」的优化。
func chatToGeminiRequest(body []byte) ([]byte, error) {
	root, err := parseRoot(body)
	if err != nil {
		return nil, err
	}
	s := &geminiChatSource{
		dir: domain.ProtocolConvertChatToGemini,
		b: newGeminiReq(domain.ProtocolConvertChatToGemini,
			root.Get("model").String(), root.Get("stream").Type == gjson.True),
		callNames: map[string]string{},
	}
	s.mapTop(root)
	if err := s.mapMessages(s.messages); err != nil {
		return nil, err
	}
	if len(s.b.contents) == 0 {
		// 空 contents 换上游 400 不如本地拒：连一条可承载消息都没有的请求不是
		// 「模型收到空输入」，而是客户端根本没给内容。
		return nil, fmt.Errorf("%w: messages has no representable content", errGeminiRequest)
	}
	return s.b.finish(), nil
}

// geminiChatSource chat 源 → gemini 请求映射的有状态上下文。
type geminiChatSource struct {
	// toolTurn 上一条映射成功的消息是 tool 结果（连续 tool 结果共享同一个 user 轮：
	// 并行调用的 N 个 functionResponse 是**同一 turn 的多个 part**，不是 N 个轮）。
	toolTurn bool
	dir      domain.ProtocolConvert
	b        *geminiReqBuilder
	// callNames tool_call_id → 函数名（回配 functionResponse 用；唯一的配对单点）。
	callNames map[string]string
	// messages 顶层 `messages` 数组（mapTop 的单次遍历顺手摘出，避免再扫一遍）。
	messages gjson.Result
}

// mapTop chat 顶层参数 → generationConfig / tools / toolConfig，并在同一次遍历里
// 摘出 `messages`（供内容映射用）。
//
// **单次 `ForEach` 分派**（不是逐键 `root.Get`）：gjson 的 `Result.Get` 每调一次都
// 要重新扫一遍该对象的键（大数组还要 squash 才能跳到下一个键），十几条顶参就是
// 十几次全量扫描。本方向的请求体是既有方向里最大的（messages + tools），A17 的
// 1.2× 预算主要就卡在这条上——故这里是**一次**扫描。
func (s *geminiChatSource) mapTop(root gjson.Result) {
	cfg := s.b.config()
	var (
		maxOut, maxOutLegacy string
		rf, reasoning        gjson.Result
		tools, toolChoice    gjson.Result
		stop                 gjson.Result
		topK                 gjson.Result
	)
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "model", "stream":
			// 调用方已读（决定 URL 里的模型与动作）。
		case "messages":
			s.messages = v
		case "max_completion_tokens":
			maxOut = rawNumber(v)
		case "max_tokens":
			maxOutLegacy = rawNumber(v)
		case "temperature":
			cfg.temperature = rawNumber(v)
		case "top_p":
			cfg.topP = rawNumber(v)
		case "seed":
			cfg.seed = rawNumber(v)
		case "frequency_penalty":
			cfg.frequencyPenalty = rawNumber(v)
		case "presence_penalty":
			cfg.presencePenalty = rawNumber(v)
		case "n":
			cfg.candidateCount = rawNumber(v)
		case "top_k":
			topK = v
		case "stop":
			stop = v
		case "response_format":
			rf = v
		case "reasoning_effort":
			reasoning = v
		case "tools":
			tools = v
		case "tool_choice":
			toolChoice = v
		case "stream_options":
			// gemini 的流式没有 include_usage 开关（usageMetadata 恒在帧内）。
			// 显式 null 等于没传（与下面 default 分支同一道空值门）：`null` 计一次
			// drop 会让线上「客户端传了 null」看起来像「我们丢了配置」。
			if v.Type != gjson.Null && v.Exists() {
				noteReqDrop(s.dir, geminiReqDropStreamOptions)
			}
		default:
			if geminiReqIgnoredTop[k.Str] && v.Type != gjson.Null && v.Exists() {
				noteReqDrop(s.dir, k.Str)
			}
		}
		return true
	})

	// 输出上限：max_completion_tokens 是新名（优先），max_tokens 是旧名。
	if maxOut == "" {
		maxOut = maxOutLegacy
	}
	cfg.maxOutputTokens = maxOut
	if topK.Exists() && topK.Type != gjson.Null {
		// chat 侧没有 top_k（与 mess_chat_req.go 同口径：收到则丢 + 计数）。
		noteReqDrop(s.dir, geminiReqDropTopK)
	}
	// stop：字符串或数组，**不截断**（gemini 的 stopSequences 没有 4 条上限）。
	if stop.Exists() && stop.Type != gjson.Null {
		switch {
		case stop.Type == gjson.String:
			cfg.stop = append(cfg.stop, string(appendJSONString(nil, stop.Str)))
		case stop.IsArray():
			for _, it := range stop.Array() {
				if it.Type == gjson.String {
					cfg.stop = append(cfg.stop, string(appendJSONString(nil, it.Str)))
				}
			}
		}
	}
	s.mapResponseFormat(rf, cfg)
	s.mapReasoning(reasoning, cfg)
	s.mapTools(tools)
	s.mapToolChoice(toolChoice)
}

// mapResponseFormat response_format → responseMimeType(+responseSchema)。
//
// `json_object` 只设 mime（无 schema）；`json_schema` 走 schema 逆变换单点。
// 其它 type 无载体 ⇒ 计 `response_format`（族键）。
func (s *geminiChatSource) mapResponseFormat(rf gjson.Result, cfg *geminiReqConfig) {
	if !rf.IsObject() {
		if rf.Exists() && rf.Type != gjson.Null {
			noteReqDrop(s.dir, "response_format")
		}
		return
	}
	switch rf.Get("type").String() {
	case "json_object":
		cfg.responseMimeType = string(appendJSONString(nil, "application/json"))
	case "json_schema":
		cfg.responseMimeType = string(appendJSONString(nil, "application/json"))
		if schema := rf.Get("json_schema.schema"); schema.IsObject() {
			cfg.responseSchema = chatSchemaToGemini(schema, s.dir)
		}
		return
	default:
		noteReqDrop(s.dir, "response_format")
	}
}

// mapReasoning reasoning_effort → thinkingConfig{thinkingBudget, includeThoughts}。
//
// 档位表复用既有 `thinkingBudgetByEffort`（effort → budget 的唯一表）；不在表内
// （none / minimal / 未知值）⇒ 不写 thinkingConfig 且计 `reasoning_effort`——静默
// 丢掉等于客户端以为开了思考。
func (s *geminiChatSource) mapReasoning(v gjson.Result, cfg *geminiReqConfig) {
	if v.Type != gjson.String {
		return
	}
	b := budgetForEffort(v.Str)
	if b <= 0 {
		noteReqDrop(s.dir, geminiReqDropReasoningEffort)
		return
	}
	cfg.thinkingBudget, cfg.hasThinking = b, true
}

// mapTools chat tools[] → functionDeclarations（非 function 类型的工具无载体，计族键）。
func (s *geminiChatSource) mapTools(tools gjson.Result) {
	if !tools.IsArray() {
		return
	}
	for _, t := range tools.Array() {
		if t.Get("type").String() != "function" {
			noteReqDrop(s.dir, "tool_type")
			continue
		}
		fn := t.Get("function")
		name := fn.Get("name").String()
		if name == "" {
			noteReqDrop(s.dir, "tool_type")
			continue
		}
		params := fn.Get("parameters")
		if params.IsObject() {
			s.b.addToolDecl(name, fn.Get("description").String(), chatSchemaToGemini(params, s.dir))
			continue
		}
		// 零参工具：gemini 的 parameters 可省，但显式给空对象 schema 与既有
		// chat→mess / resp→mess 的 emptyObjectSchema 同口径（上游对缺省更挑剔）。
		s.b.addToolDecl(name, fn.Get("description").String(), []byte(`{"type":"OBJECT"}`))
	}
}

// mapToolChoice tool_choice → toolConfig.functionCallingConfig。
func (s *geminiChatSource) mapToolChoice(tc gjson.Result) {
	switch {
	case tc.Type == gjson.String:
		switch tc.Str {
		case "auto":
			s.b.setToolMode("AUTO")
		case "none":
			s.b.setToolMode("NONE")
		case "required":
			s.b.setToolMode("ANY")
		default:
			noteReqDrop(s.dir, "tool_choice")
		}
	case tc.IsObject():
		if name := tc.Get("function.name").String(); name != "" {
			// 指定具体函数：ANY + allowedFunctionNames 收窄（语义强于 required）。
			s.b.setToolMode("ANY", name)
			return
		}
		noteReqDrop(s.dir, "tool_choice")
	}
}

// mapMessages messages[] → contents 轮次。
func (s *geminiChatSource) mapMessages(msgs gjson.Result) error {
	if !msgs.IsArray() {
		return nil
	}
	// `ForEach` 而不是 `.Array()`：后者给整数组分配一个 Result 切片（大对话按
	// 消息数放大），前者的回调参数是值类型。
	var err error
	msgs.ForEach(func(_, m gjson.Result) bool {
		err = s.mapMessage(m)
		return err == nil
	})
	return err
}

// mapMessage 单条消息。角色语义（spec §4.4）：
//
//	system / developer → systemInstruction 文本片段（不进 contents）
//	user               → role:"user" 轮
//	assistant          → role:"model" 轮（content + tool_calls）
//	tool / function    → role:"user" 轮里的 functionResponse part
//
// 未知角色 ⇒ 计 `role` 且整条跳过（内容不猜）。
func (s *geminiChatSource) mapMessage(m gjson.Result) error {
	if !m.IsObject() {
		return nil
	}
	// **一次遍历**取四个键（不是四次 `Get`：每次 Get 都要把该对象重扫一遍）。
	var role, content, toolCalls, toolCallID gjson.Result
	m.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "role":
			role = v
		case "content":
			content = v
		case "tool_calls":
			toolCalls = v
		case "tool_call_id":
			toolCallID = v
		}
		return true
	})
	switch role.Str {
	case "system", "developer":
		s.mapSystem(content)
		return nil
	case "user":
		s.toolTurn = false
		s.b.turn(`"user"`)
		s.mapContent(content, false)
		return nil
	case "assistant":
		s.toolTurn = false
		s.b.turn(`"model"`)
		s.mapContent(content, true)
		s.mapToolCalls(toolCalls)
		return nil
	case "tool", "function":
		// 连续的 tool 结果累积进**同一** user 轮（并行 tool call 的官方形态）：
		// 每遇到一条就 `turn("user")` 会产出 N 个连续 user 轮、每轮一个
		// functionResponse，上游会当成 N 轮独立对话。
		if !s.toolTurn {
			s.b.turn(`"user"`)
			s.toolTurn = true
		}
		s.mapToolResult(toolCallID, content)
		return nil
	}
	s.toolTurn = false
	noteReqDrop(s.dir, geminiReqDropRole)
	return nil
}

// mapSystem system/developer 的 content（字符串或 text part 数组）→ 折叠文本。
func (s *geminiChatSource) mapSystem(content gjson.Result) {
	switch {
	case content.Type == gjson.String:
		s.b.systemTextLiteral([]byte(content.Raw))
	case content.IsArray():
		content.ForEach(func(_, p gjson.Result) bool {
			var text gjson.Result
			p.ForEach(func(k, v gjson.Result) bool {
				if k.Str == "text" {
					text = v
				}
				return true
			})
			if text.Type == gjson.String {
				s.b.systemTextLiteral([]byte(text.Raw))
			}
			return true
		})
	}
}

// mapContent user/assistant 的内容：字符串直接成 text part；数组逐 part 投影。
func (s *geminiChatSource) mapContent(content gjson.Result, assistant bool) {
	switch {
	case content.Type == gjson.String:
		s.b.partTextRaw([]byte(content.Raw))
	case content.IsArray():
		content.ForEach(func(_, p gjson.Result) bool {
			s.mapContentPart(p, assistant)
			return true
		})
	}
}

// mapContentPart 一个内容 part：
//
//	{"type":"text"}                        → text part（空文本跳过）
//	{"type":"image_url","image_url":{url}} → inlineData（仅 4 种 image/* 的 data URL）
//	其余                                    → 计 `part_type` 族键
//
// assistant 轮里的 image_url 是**输出**图片（gemini 的 model 轮不容纳 inlineData
// 作为历史），一律计 `part_type`。
func (s *geminiChatSource) mapContentPart(p gjson.Result, assistant bool) {
	var typ, text, imageURL gjson.Result
	p.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "type":
			typ = v
		case "text":
			text = v
		case "image_url":
			imageURL = v
		}
		return true
	})
	switch typ.Str {
	case "text":
		if text.Type == gjson.String {
			s.b.partTextRaw([]byte(text.Raw))
		}
	case "image_url":
		if assistant {
			noteReqDrop(s.dir, geminiReqDropPartType)
			return
		}
		var url gjson.Result
		imageURL.ForEach(func(k, v gjson.Result) bool {
			if k.Str == "url" {
				url = v
			}
			return true
		})
		s.mapImage(url.Str)
	default:
		// 音频/文件/refusal 等：gemini 的 part 无对应载体（族键，类型名不拼进键）。
		noteReqDrop(s.dir, geminiReqDropPartType)
	}
}

// geminiInlineMimes gemini 原生支持的 4 种图片 mime（其余 mime 的 data URL 不发）。
var geminiInlineMimes = []string{"image/png", "image/jpeg", "image/webp", "image/heic"}

// mapImage image_url.url → inlineData。
//
//	data:<mime>;base64,<data>  → 4 种 image/* 接受；其它 mime → 计 image_data_mime
//	http(s)://…                → 计 image_url_remote（需 Files API，跨上游不可移植）
//
// 单点：`data:` 前缀的解析与 base64 形态门都在这里，不复制到 resp/mess 源。
func (s *geminiChatSource) mapImage(url string) {
	if url == "" {
		noteReqDrop(s.dir, geminiReqDropImageURLRemote)
		return
	}
	if !hasPrefixFold(url, "data:") {
		noteReqDrop(s.dir, geminiReqDropImageURLRemote)
		return
	}
	// data:<mime>;base64,<payload>
	rest := url[len("data:"):]
	sep := indexByte(rest, ';')
	if sep < 0 || !hasPrefixFold(rest[sep:], ";base64,") {
		noteReqDrop(s.dir, geminiReqDropImageDataMime)
		return
	}
	mime := rest[:sep]
	payload := rest[sep+len(";base64,"):]
	if !slices.Contains(geminiInlineMimes, mime) || !isBase64ish(payload) {
		noteReqDrop(s.dir, geminiReqDropImageDataMime)
		return
	}
	s.b.partInline(mime, payload)
}

// mapToolCalls assistant 的 tool_calls[] → functionCall parts，并登记
// tool_call_id → 函数名（供后续 tool 消息回配）。
func (s *geminiChatSource) mapToolCalls(tcs gjson.Result) {
	if !tcs.IsArray() {
		return
	}
	tcs.ForEach(func(_, tc gjson.Result) bool {
		var id, fn gjson.Result
		tc.ForEach(func(k, v gjson.Result) bool {
			switch k.Str {
			case "id":
				id = v
			case "function":
				fn = v
			}
			return true
		})
		var name, args gjson.Result
		fn.ForEach(func(k, v gjson.Result) bool {
			switch k.Str {
			case "name":
				name = v
			case "arguments":
				args = v
			}
			return true
		})
		if name.Str == "" {
			noteReqDrop(s.dir, "tool_type")
			return true
		}
		if id.Str != "" {
			s.callNames[id.Str] = name.Str
		}
		s.b.partFunctionCall(name.Str, chatArgsObject(args, s.dir))
		return true
	})
}

// chatArgsObject chat 的 function.arguments（**JSON 字符串**）→ gemini 的 args 对象
// 原文。非对象/非 JSON/缺失 ⇒ `{}` + 计 `tool_arguments_nonjson`（内容不猜）。
func chatArgsObject(args gjson.Result, dir domain.ProtocolConvert) string {
	var raw string
	switch {
	case args.Type == gjson.String:
		raw = args.Str
	case args.IsObject():
		return args.Raw
	default:
		noteReqDrop(dir, geminiReqDropToolArgsNonJSON)
		return "{}"
	}
	if !gjson.Valid(raw) {
		noteReqDrop(dir, geminiReqDropToolArgsNonJSON)
		return "{}"
	}
	if v := gjson.Parse(raw); v.IsObject() {
		return v.Raw
	}
	noteReqDrop(dir, geminiReqDropToolArgsNonJSON)
	return "{}"
}

// mapToolResult role=tool 消息 → functionResponse part（函数名按 tool_call_id 回配；
// 找不到 ⇒ 计 `tool_result_orphan` 且不发——自造函数名会让上游把结果挂到不存在的
// 调用上，比丢掉更难排查）。
func (s *geminiChatSource) mapToolResult(toolCallID, content gjson.Result) {
	name, ok := s.callNames[toolCallID.Str]
	if !ok || name == "" {
		noteReqDrop(s.dir, geminiReqDropToolResultOrphan)
		return
	}
	// response 必须是对象：字符串内容包成 {"result": …}（gemini 的 resp 是 Struct）。
	resp := "{}"
	switch {
	case content.IsObject():
		resp = content.Raw
	case content.Type == gjson.String:
		buf := make([]byte, 0, len(content.Str)+16)
		buf = append(buf, `{"result":`...)
		buf = appendJSONString(buf, content.Str)
		resp = string(append(buf, '}'))
	case content.Exists() && content.Raw != "":
		buf := make([]byte, 0, len(content.Raw)+16)
		buf = append(buf, `{"result":`...)
		buf = append(buf, content.Raw...)
		resp = string(append(buf, '}'))
	}
	s.b.partFunctionResponse(name, resp)
}

// hasPrefixFold ASCII 大小写无关的前缀判定（mime 与 data URL 前缀的大小写不敏感）。
func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c, p := s[i], prefix[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if p >= 'A' && p <= 'Z' {
			p += 'a' - 'A'
		}
		if c != p {
			return false
		}
	}
	return true
}

// indexByte 单字节查找（避免为一次查找引 bytes 包；热路径单遍扫描）。
func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}
