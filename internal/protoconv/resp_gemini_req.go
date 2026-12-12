// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// respToGeminiRequest 客户端 OpenAI Responses 请求 → Gemini
// GenerateContentRequest（spec resp-mess-to-gemini §4.3，T3-1）。
//
// 与 `chatToGeminiRequest` 同构：发射面**全部**由 `gemini_req.go` 的
// `geminiReqBuilder` 承担（三个 gemini 上游方向共用同一份构造器），本文件只有
// resp 源的**逐字段映射**——读顶层参数 → 构造器 setter，读 `input[]` → contents。
//
// 关键取舍（逐条在 spec §4.3 表里有出处）：
//   - `instructions` → `systemInstruction` 文本片段（`\n` 折叠，`systemTextLiteral`
//     口径）；`input[]` 里 role=system/developer 的 message 也追加进去；
//   - `input` 是字符串 → 单条 user 内容；是数组 → 逐 item 映射；
//   - `function_call` → `functionCall`；`function_call_output` 按 `call_id`
//     **顺序回配**函数名（**本文件单点**），孤儿/重复 ⇒ 计 `tool_result_orphan` 且不发；
//   - `reasoning` item **不回放**（builder 无 thought 原语，`thought:true` 是未验证的
//     请求面字段）⇒ 计 `reasoning_replay`；`encrypted_content` 另计；
//   - 图片走 `geminiInlineImage` 单点（data URL 解析 + 4 种 mime 白名单在基座）；
//     `file_id` / `input_file` 无载体 ⇒ `image_file` / `input_file`；
//   - 目标协议无载体的顶层参数按 §4.2.2 的固定表计数（**禁止**拼客户端字节）。
//
// 请求体照既有口径写 `model` + `stream`（proxy 的 reqModel / validateNonStreamBody
// 在转换之后读它们），真正出网前由传输层剥离（spec §4.3）——故本函数**不**做任何
// 「不要 model」的优化。
func respToGeminiRequest(body []byte) ([]byte, error) {
	root, err := parseRoot(body)
	if err != nil {
		return nil, err
	}
	if err := rejectRespGeminiStateful(root); err != nil {
		return nil, err
	}
	s := &geminiRespSource{
		dir: domain.ProtocolConvertRespToGemini,
		b: newGeminiReq(domain.ProtocolConvertRespToGemini,
			root.Get("model").String(), root.Get("stream").Type == gjson.True),
		callNames: map[string]string{},
		callUsed:  map[string]bool{},
	}
	s.mapTop(root)
	s.mapInput(s.input)
	return s.b.finish(), nil
}

// respGeminiStatefulFields 触发 `ErrStatefulFields` 的有状态字段（spec §4.3/§11-13
// 裁决：与既有 `resp_to_chat` 同口径——整段多轮历史不可承载，静默丢弃会让客户端
// 只看到"模型突然变笨"）。
var respGeminiStatefulFields = []string{
	"previous_response_id", "conversation", "prompt", "context_management",
}

// rejectRespGeminiStateful 有状态字段整请求拒绝（复用 `ErrStatefulFields` 与 proxy
// 的 400 分类，**不新增 sentinel**）。
//
// `prompt` 与其它字段的差别：它带**内容**（模板化输入），先计一次
// `prompt_rejected` 再拒 —— 模板展开后的内容在上游眼里不可区分，运营需要看到
// "这一单其实是模板请求"（spec §4.3 表的尾行 / errata E3）。**判据是「存在且非
// null」**（对象/字符串/数组一视同仁）：`{"id":…}` 对象、指向模板的字符串、
// 数组形态都是模板请求；只有 `null`（= 显式清空）等价于没传。非对象形态**不再**
// 静默放行（A 侧评审：那会让字符串/数组形态的模板请求以「模型变笨」告终）。
func rejectRespGeminiStateful(root gjson.Result) error {
	hit := false
	for _, f := range respGeminiStatefulFields {
		v := fieldRaw(root, f)
		if !v.Exists() || v.Type == gjson.Null {
			continue
		}
		if f == "prompt" {
			noteReqDrop(domain.ProtocolConvertRespToGemini, geminiReqDropPromptRejected)
		}
		hit = true
	}
	if hit {
		return ErrStatefulFields
	}
	return nil
}

// geminiRespSource resp 源 → gemini 请求映射的有状态上下文。
type geminiRespSource struct {
	dir domain.ProtocolConvert
	b   *geminiReqBuilder
	// input 顶层 `input`（mapTop 的单次遍历顺手摘出，避免再扫一遍）。
	input gjson.Result
	// toolTurn 上一条映射成功的 item 是 function_call_output（连续结果共享同一个
	// user 轮：N 个 functionResponse 是**同一 turn 的多个 part**，不是 N 个轮）。
	toolTurn bool
	// callNames call_id → 函数名；callUsed 已回配过（重复结果 → 计孤儿）。
	callNames map[string]string
	callUsed  map[string]bool
}

// mapTop resp 顶层参数 → generationConfig / tools / toolConfig，并在同一次遍历里
// 摘出 `input`（**单次 `ForEach` 分派**，不是逐键 `root.Get`：后者每次都要重扫
// 整个对象，十几条顶参就是十几次全量扫描）。
func (s *geminiRespSource) mapTop(root gjson.Result) {
	cfg := s.b.config()
	var (
		maxOut, temperature, topP string
		maxOutN                   int64 // budget 基数（与写出值同源：gjsonNumInt 截断口径）
		tools, toolChoice         gjson.Result
		reasoning, textFmt        gjson.Result
	)
	root.ForEach(func(k, v gjson.Result) bool {
		switch k.Str {
		case "model", "stream":
			// 调用方已读（决定 URL 里的模型与动作）。
		case "previous_response_id", "conversation", "prompt", "context_management":
			// 有状态字段在入口已整请求拒绝（走到这里说明是 null/空对象）。
		case "input":
			s.input = v
		case "instructions":
			if v.Type == gjson.String {
				s.b.systemTextLiteral([]byte(v.Raw))
			}
		case "max_output_tokens":
			maxOut, maxOutN = rawNumber(v), gjsonNumInt(v)
		case "temperature":
			temperature = rawNumber(v)
		case "top_p":
			topP = rawNumber(v)
		case "tools":
			tools = v
		case "tool_choice":
			toolChoice = v
		case "reasoning":
			reasoning = v
		case "text":
			textFmt = v.Get("format")
		case "parallel_tool_calls":
			// gemini 没有"并行调用开关"（functionCallingConfig 也没有对应位）⇒
			// 无载体，计数（§4.2.2 明确把它排除在无载体表外，单独一义）。
			if v.Type != gjson.Null && v.Exists() {
				noteReqDrop(s.dir, geminiReqDropParallelToolCalls)
			}
		default:
			if geminiReqIgnoredResp[k.Str] && v.Type != gjson.Null && v.Exists() {
				noteReqDrop(s.dir, k.Str)
			}
		}
		return true
	})
	cfg.maxOutputTokens = maxOut
	cfg.temperature = temperature
	cfg.topP = topP
	// 思考预算与结构化输出都在顶参读完**之后**算：两者都要 `max_output_tokens`
	// 作钳制基数（先算会拿到零值 ⇒ 误判"钳到过小"）。
	s.mapTextFormat(textFmt, cfg)
	s.mapReasoning(reasoning, maxOutN)
	s.mapTools(tools)
	s.mapToolChoice(toolChoice)
}

// mapTextFormat resp 的 `text.format` → responseMimeType(+responseSchema)。
//
// `json_object` 只设 mime（无 schema）；`json_schema` 走 schema 逆变换单点
// （`chatSchemaToGemini`，20 键白名单唯一实现）。缺 `schema` 的 json_schema 是
// 非法体 ⇒ 计 `text_format_invalid` 且**不写** responseSchema（写半个 schema 会让
// 上游 400，比退回纯文本更差）。
func (s *geminiRespSource) mapTextFormat(fmtv gjson.Result, cfg *geminiReqConfig) {
	if !fmtv.Exists() || fmtv.Type == gjson.Null {
		return
	}
	if !fmtv.IsObject() {
		noteReqDrop(s.dir, geminiReqDropTextFormatInvalid)
		return
	}
	switch fmtv.Get("type").String() {
	case "text":
		// 纯文本：gemini 缺省就是文本 ⇒ 不写 responseMimeType（不计数）。
	case "json_object":
		cfg.responseMimeType = string(appendJSONString(nil, "application/json"))
	case "json_schema":
		schema := fmtv.Get("schema")
		if !schema.IsObject() {
			noteReqDrop(s.dir, geminiReqDropTextFormatInvalid)
			return
		}
		cfg.responseMimeType = string(appendJSONString(nil, "application/json"))
		cfg.responseSchema = chatSchemaToGemini(schema, s.dir)
	default:
		noteReqDrop(s.dir, geminiReqDropTextFormatInvalid)
	}
}

// mapReasoning resp 的 `reasoning.effort` → thinkingConfig（effort 路径单点
// `setThinkingFromEffort`：表数据唯一、两义计数键、钳制算式都在基座）。
//
// effort 归一必须用 `chatEffort`（返 `v.Str`）：`respChatEffort` 返回**带引号的
// `v.Raw`**，喂精确串查表恒 miss（v3-I1）。
func (s *geminiRespSource) mapReasoning(reasoning gjson.Result, maxOut int64) {
	if !reasoning.IsObject() {
		return
	}
	effort := chatEffort(reasoning.Get("effort"))
	if effort == "" {
		// effort 键缺失 ⇒ 客户端没要求思考；键存在但不在枚举白名单 ⇒ 计一次
		// （"说了要思考、但档位我们不认"必须可见）。
		if v := reasoning.Get("effort"); v.Exists() && v.Type != gjson.Null {
			noteReqDrop(s.dir, geminiReqDropReasoningEffort)
		}
		return
	}
	s.b.setThinkingFromEffort(effort, maxOut)
}

// mapTools resp 的 `tools[]` → functionDeclarations。
//
// resp 的工具是**扁平**形态（`{type:"function",name,description,parameters}`），
// 没有嵌套 `function` 对象。非 function 类型（web_search / file_search /
// image_generation / custom …）在 gemini 侧没有 declarative 载体 ⇒ 计 `tool_custom`
// （族键，客户端类型名不入键）。
func (s *geminiRespSource) mapTools(tools gjson.Result) {
	if !tools.IsArray() {
		return
	}
	for _, t := range tools.Array() {
		if t.Get("type").String() != "function" {
			noteReqDrop(s.dir, geminiReqDropToolCustom)
			continue
		}
		name := t.Get("name").String()
		if name == "" {
			noteReqDrop(s.dir, geminiReqDropToolCustom)
			continue
		}
		desc := t.Get("description").String()
		if params := t.Get("parameters"); params.IsObject() {
			s.b.addToolDecl(name, desc, chatSchemaToGemini(params, s.dir))
			continue
		}
		// 零参工具：显式给空对象 schema（与 chat→mess / resp→mess /
		// gemini→mess 三处 emptyObjectSchema 同口径；上游对整键缺失更挑剔）。
		s.b.addToolDecl(name, desc, []byte(`{"type":"OBJECT"}`))
	}
}

// mapToolChoice resp 的 `tool_choice` → toolConfig.functionCallingConfig。
//
// 四型：`auto`→AUTO、`none`→NONE、`required`→ANY、`{type:"function",name}`→ANY +
// allowedFunctionNames 收窄。其余形态（`{type:"allowed_tools"}` /
// `{type:"computer"}` …）无载体 ⇒ 计 `tool_choice_unsupported`。
func (s *geminiRespSource) mapToolChoice(tc gjson.Result) {
	if !tc.Exists() || tc.Type == gjson.Null {
		return
	}
	if tc.Type == gjson.String {
		switch tc.Str {
		case "auto":
			s.b.setToolMode("AUTO")
		case "none":
			s.b.setToolMode("NONE")
		case "required":
			s.b.setToolMode("ANY")
		default:
			noteReqDrop(s.dir, geminiReqDropToolChoiceUnsupp)
		}
		return
	}
	if name := tc.Get("name").String(); tc.Get("type").String() == "function" && name != "" {
		s.b.setToolMode("ANY", name)
		return
	}
	noteReqDrop(s.dir, geminiReqDropToolChoiceUnsupp)
}

// mapInput resp 的 `input`（字符串或 item 数组）→ contents 轮次。
func (s *geminiRespSource) mapInput(input gjson.Result) {
	switch {
	case input.Type == gjson.String:
		if input.Str == "" {
			return
		}
		s.b.turn(`"user"`)
		s.b.partTextRaw([]byte(input.Raw))
	case input.IsArray():
		// `ForEach` 而不是 `.Array()`：后者给整个数组分配一个 Result 切片（长
		// 对话按 item 数放大），前者的回调参数是值类型。
		input.ForEach(func(_, item gjson.Result) bool {
			s.mapItem(item)
			return true
		})
	}
}

// mapItem 单个 input item（spec §4.3 表）。角色语义：
//
//	message role=user              → role:"user" 轮
//	message role=assistant         → role:"model" 轮
//	message role=system/developer  → systemInstruction 片段（不进 contents）
//	function_call                  → model 轮的 functionCall part
//	function_call_output           → user 轮的 functionResponse part（按 call_id 回配）
//	reasoning                      → **不回放**（计 reasoning_replay）
//	其余（20+ 成员开放联合）        → 计 item_unknown
func (s *geminiRespSource) mapItem(item gjson.Result) {
	if !item.IsObject() {
		noteReqDrop(s.dir, geminiReqDropItemUnknown)
		return
	}
	switch item.Get("type").String() {
	case "message":
		s.mapMessageItem(item)
	case "function_call":
		s.mapFunctionCall(item)
	case "function_call_output":
		s.mapFunctionCallOutput(item)
	case "reasoning":
		// thought 回放无原语（spec §4.2.4/§11-12 裁决）：计一次族键；加密思考
		// 另计一次（它与文本是两种丢失）。
		noteReqDrop(s.dir, geminiReqDropReasoningReplay)
		if enc := item.Get("encrypted_content"); enc.Type == gjson.String && enc.Str != "" {
			noteReqDrop(s.dir, geminiReqDropEncrypted)
		}
	default:
		noteReqDrop(s.dir, geminiReqDropItemUnknown)
	}
}

// mapMessageItem message item：非 assistant 且非 user 的角色（system/developer）折叠
// 进 systemInstruction；未知角色整条跳过 + 计 `role`（内容不猜）。
func (s *geminiRespSource) mapMessageItem(item gjson.Result) {
	role := item.Get("role").String()
	content := item.Get("content")
	switch role {
	case "system", "developer":
		s.mapSystemPart(content)
		s.toolTurn = false
	case "user", "assistant":
		lit := `"user"`
		if role == "assistant" {
			lit = `"model"`
		}
		s.b.turn(lit)
		s.toolTurn = false
		if content.Type == gjson.String {
			if content.Str != "" {
				s.b.partTextRaw([]byte(content.Raw))
			}
			return
		}
		if !content.IsArray() {
			return
		}
		content.ForEach(func(_, p gjson.Result) bool {
			s.mapContentPart(p)
			return true
		})
	default:
		noteReqDrop(s.dir, geminiReqDropRole)
		s.toolTurn = false
	}
}

// mapSystemPart role=system/developer 的 message content → systemInstruction 片段。
// 非文本 part（图片/文件/未知）在 systemInstruction 里无载体 ⇒ 计 `part_type`。
func (s *geminiRespSource) mapSystemPart(content gjson.Result) {
	if content.Type == gjson.String {
		s.b.systemTextLiteral([]byte(content.Raw))
		return
	}
	if !content.IsArray() {
		return
	}
	content.ForEach(func(_, p gjson.Result) bool {
		switch p.Get("type").String() {
		case "input_text", "output_text", "text":
			if t := p.Get("text"); t.Type == gjson.String {
				s.b.systemTextLiteral([]byte(t.Raw))
			}
		default:
			noteReqDrop(s.dir, geminiReqDropPartType)
		}
		return true
	})
}

// mapContentPart message.content[] 的一个 part（user / assistant 轮）。
func (s *geminiRespSource) mapContentPart(p gjson.Result) {
	switch p.Get("type").String() {
	case "input_text", "output_text", "text":
		if t := p.Get("text"); t.Type == gjson.String && t.Str != "" {
			s.b.partTextRaw([]byte(t.Raw))
		}
	case "input_image":
		// `image_url` 是字符串（http(s) 或 data URL）；`file_id` 形态需 Files API
		// ⇒ 计 `image_file`（与 resp→chat 同口径）。
		if u := p.Get("image_url"); u.Type == gjson.String {
			geminiInlineImage(s.b, s.dir, u.Str)
			return
		}
		noteReqDrop(s.dir, geminiReqDropImageFile)
	case "input_file":
		// gemini 请求侧的 file 载体是 fileData（Files API 产物），仓内零先例且
		// `decodeGeminiPart` 把 fileData 记丢（收/发不对称）⇒ 不发、计数。
		noteReqDrop(s.dir, geminiReqDropInputFile)
	default:
		noteReqDrop(s.dir, geminiReqDropPartType)
	}
}

// mapFunctionCall function_call item → functionCall part，并登记 call_id → name
// （供后续 function_call_output 回配；**本文件单点**）。
func (s *geminiRespSource) mapFunctionCall(item gjson.Result) {
	id := item.Get("call_id")
	name := item.Get("name")
	if id.Type != gjson.String || name.Type != gjson.String || name.Str == "" {
		noteReqDrop(s.dir, geminiReqDropItemUnknown)
		s.toolTurn = false
		return
	}
	// `arguments` 是「装着 JSON 的字符串」：解析成对象才能进 functionCall.args
	// （gemini 的 args 是 Struct 对象）。缺失/空 ⇒ `{}`；非 JSON ⇒ `{}` + 计数
	// （把非法字符串塞给上游只会换一个 400，且线上看不出是谁的错）。
	args := "{}"
	if a := item.Get("arguments"); a.Type == gjson.String && a.Str != "" {
		if gjson.Valid(a.Str) && gjson.Parse(a.Str).IsObject() {
			args = a.Str
		} else {
			noteReqDrop(s.dir, geminiReqDropToolArgsNonJSON)
		}
	}
	s.b.turn(`"model"`)
	s.b.partFunctionCall(name.Str, args)
	s.callNames[id.Str] = name.Str
	s.toolTurn = false
}

// mapFunctionCallOutput function_call_output item → functionResponse part。
//
// 回配键是 `call_id`（与声明顺序无关：结果 item 可以晚于声明出现）。孤儿（找不到
// 声明）与重复（同一 id 的第二个结果）都无从表达 ⇒ 计 `tool_result_orphan` 且
// **不发**（gemini 会按 name 回配，名字错了比缺一条更糟）。
func (s *geminiRespSource) mapFunctionCallOutput(item gjson.Result) {
	id := item.Get("call_id").String()
	name, ok := s.callNames[id]
	if id == "" || !ok || s.callUsed[id] {
		noteReqDrop(s.dir, geminiReqDropToolResultOrphan)
		s.toolTurn = false
		return
	}
	s.callUsed[id] = true
	if !s.toolTurn {
		// 连续结果共享同一个 user 轮（并行调用的 N 个 functionResponse 是同一
		// turn 的多个 part）。
		s.b.turn(`"user"`)
		s.toolTurn = true
	}
	s.b.partFunctionResponse(name, functionResponseBody(item.Get("output")))
}

// functionResponseBody function_call_output.output → functionResponse.response 的
// JSON 对象文本。gemini 要求 response 是 **Struct（对象）**：
//
//	对象            → 原样（最常见的形态）
//	字符串/数字/布尔 → `{"result":<原值>}`（与 chat→gemini 的 tool 消息同一包装口径）
//	缺失/null/数组   → `{}`（数组无法塞进 Struct；不猜键名）
func functionResponseBody(out gjson.Result) string {
	switch {
	case out.IsObject():
		return out.Raw
	case out.Type == gjson.String, out.Type == gjson.Number, out.Type == gjson.True, out.Type == gjson.False:
		buf := make([]byte, 0, len(out.Raw)+16)
		buf = append(buf, `{"result":`...)
		return string(append(buf, out.Raw...)) + "}"
	}
	return "{}"
}
