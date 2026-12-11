// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// geminiToMessRequest 客户端 Gemini GenerateContentRequest → Anthropic Messages
// 请求（spec gemini-to-mess §4.2 逐行表）。
//
// 结构（spec §2.1，T2a 已收敛）：**唯一**映射遍历在 `walkGeminiRequest`
// （gemini_in.go），本文件只是 mess 目标的发射器——与 chat / resp 发射器共用
// 同一份遍历、同一份 call id 配对（`geminiCallIDs`）、同一份 schema 清洗
// （`geminiSchemaJSON`）、同一份 system 折叠（`appendSystemFold`）。
//
// 与两个既有目标的关键差异（§4.2 / §6.2 版本绑定）：
//   - 目标形态绑定 **`message_create_params.py` main（v2.20.0）** 的字段全集：
//     有 `output_config`，**没有** `temperature`/`top_p`/`top_k` ⇒ 三个采样参数
//     一律计数丢弃（既有 mess 方向仍写它们，那是 T1 期口径，本切片不改，见 §11）；
//   - 工具结果有真载体且 `tool_use_id` **必须**指向既有调用 ⇒ 孤儿
//     `functionResponse` 丢弃 + 计数（与 resp 目标同口径；chat 目标自造 id）；
//   - 思考走 `thinking.budget_tokens`（客户端给的是**确切预算**，经区间钳制），
//     不是 effort 档位；
//   - 结构化输出走 `output_config.format`（无 `json_object` 等价物 ⇒ 无 schema
//     时计数而不是退回 json_object）。
func geminiToMessRequest(body []byte) ([]byte, error) {
	s := &geminiMessSink{
		dir:   domain.ProtocolConvertGeminiToMess,
		model: gjson.GetBytes(body, "model"),
	}
	if err := walkGeminiRequest(body, s); err != nil {
		return nil, err
	}
	return s.finish()
}

// geminiMessImageMimes Mess `image.source` 接受的 media_type（官方 Literal 恰这
// 四个图片格式）。其余 mime 只能计数——硬塞会让上游按 400 处理。
var geminiMessImageMimes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/gif":  {},
	"image/webp": {},
}

// geminiMessPDFMime Mess `document.source` 接受的 PDF media_type。
const geminiMessPDFMime = "application/pdf"

// geminiMessThinkingFloor `budget_tokens` 的官方下限（spec §3：至少 1024）。
const geminiMessThinkingFloor = 1024

// geminiMessSink gemini 请求 → Messages 请求的发射器。
//
// 顶层键按字母序写出：max_tokens / messages / model / output_config /
// stop_sequences / system / thinking / tool_choice / tools（字节 golden 钉住）。
type geminiMessSink struct {
	dir   domain.ProtocolConvert
	model gjson.Result

	sysTexts []string        // systemInstruction 文本片段（finish 时折叠成 system）
	gc       geminiGenConfig // generationConfig（finish 时统一发射）
	decls    []gjson.Result  // 扁平化的 functionDeclarations
	tcfg     geminiToolConfig

	msgs []byte // messages[] 元素拼接（不含外层 [ ]）
	n    int    // 已写出消息数（决定前导逗号）
	ids  geminiCallIDs

	// 当前**打开**的 messages[] 元素。首次写入内容块时才打开（全被丢弃的一轮
	// 不产元素：`content:[]` 是上游会拒的形态），角色与上一元素相同则继续追加
	// ——这就是 §4.2「相邻同 role 合并」的唯一实现点。
	open     bool
	asst     bool // 打开元素是否 assistant
	nblocks  int  // 打开元素已有的内容块数
	turnAsst bool // 当前 contents[] 元素的角色（beginTurn 设定）
}

// --- geminiReqSink 实现 ---

func (s *geminiMessSink) systemPart(v gjson.Result) error {
	s.sysTexts = append(s.sysTexts, v.Raw)
	return nil
}

func (s *geminiMessSink) beginTurn(role string) error {
	s.turnAsst = role == "model"
	return nil
}

// endTurn 不在这里收尾：收尾点必须是"下一个块的 role 不同"或 finish()——按轮
// 收尾会让相邻同 role 的两轮各占一个 messages[] 元素（§4.2 要求合并）。
func (s *geminiMessSink) endTurn() error { return nil }

func (s *geminiMessSink) textPart(v gjson.Result) error {
	// thought:true 的历史 part 已在遍历层计数（parts_thought），这里仍按文本
	// 发出（三方向同口径：计数但不丢内容）。
	out := make([]byte, 0, len(v.Raw)+24)
	out = append(out, `{"text":`...)
	out = append(out, v.Raw...)
	out = append(out, `,"type":"text"}`...)
	s.addBlock(out)
	return nil
}

func (s *geminiMessSink) inlineData(mime string, data gjson.Result) error {
	kind := ""
	if _, ok := geminiMessImageMimes[mime]; ok {
		kind = "image"
	} else if mime == geminiMessPDFMime {
		// document 的 media_type 只有 application/pdf（官方 Literal）⇒ 其余
		// 非图 mime 与图片白名单之外的格式一起计数。
		kind = "document"
	}
	if kind == "" {
		return s.unsupported(geminiUnsupInlineData)
	}
	out := make([]byte, 0, len(data.Raw)+96)
	out = append(out, `{"source":{"data":`...)
	out = append(out, data.Raw...) // base64 字符串字面量（validate 已保证是字符串）
	out = append(out, `,"media_type":"`...)
	out = append(out, mime...)
	out = append(out, `","type":"base64"},"type":"`...)
	out = append(out, kind...)
	out = append(out, `"}`...)
	s.addBlock(out)
	return nil
}

func (s *geminiMessSink) fileData(_ string, _ string) error {
	// 整类计数：Mess 的 url 源只承载图片/pdf 的**明确** URL，而 isHTTPURL 只判
	// 前缀，分不出 Google `files/…` 句柄与普通 https ⇒ 与 chat 目标同口径，
	// 本切片不承载（matrix D4「file 句柄永不跨协议」）。
	return s.unsupported(geminiUnsupFileData)
}

func (s *geminiMessSink) functionCall(name string, args gjson.Result) error {
	if !s.turnAsst {
		// 官方只允许 functionCall 出现在 model 轮（与两个既有目标同口径）。
		return s.unsupported(geminiUnsupFunctionCall)
	}
	id := s.ids.next(geminiCallName(name))
	out := make([]byte, 0, len(args.Raw)+96)
	out = append(out, `{"id":"`...)
	out = append(out, id...)
	out = append(out, `","input":`...)
	if args.IsObject() {
		out = append(out, args.Raw...)
	} else {
		// tool_use.input **必须**是对象（spec §3）：非对象一律 `{}` + 计数。
		// 键复用既有字面（`gemini_chat_resp.go:101` 的同一事件值，§4.5）。
		noteReqDrop(s.dir, "tool_arguments_nonjson")
		out = append(out, `{}`...)
	}
	out = append(out, `,"name":`...)
	out = append(out, name...) // 原始字面量（转义不规范化，与两个既有发射器一致）
	out = append(out, `,"type":"tool_use"}`...)
	s.addBlock(out)
	return nil
}

func (s *geminiMessSink) functionResponse(name string, response gjson.Result) error {
	if s.turnAsst {
		// model 轮里的 functionResponse 是非规范形态（与两个既有目标同口径）。
		return s.unsupported(geminiUnsupFunctionResponse)
	}
	id, ok := s.ids.match(geminiCallName(name))
	if !ok {
		// 孤儿响应：`tool_use_id` 必须指向既有调用，不能自造——伪造一个调用会让
		// 模型以为它真的发生过（与 resp 目标同口径；chat 的自造 id 是 T1 冻结
		// 行为，别拿它当先例）。
		return s.unsupported(geminiUnsupFunctionResponse)
	}
	// 响应体是任意 JSON：Mess 的 text 块只收字符串 ⇒ 紧凑 JSON 文本作为字符串
	// 值（保真，丢失的是"它原本是对象"这件事，而 Mess 没有结构化结果通道）。
	body := `""`
	if response.Exists() && response.Raw != "" {
		body = marshalRaw(response)
	}
	out := make([]byte, 0, len(body)+96)
	// 不写 is_error / status：gemini 没有这两个位，官方缺省 status=completed。
	out = append(out, `{"content":[{"text":`...)
	out = append(out, body...)
	out = append(out, `,"type":"text"}],"tool_use_id":"`...)
	out = append(out, id...)
	out = append(out, `","type":"tool_result"}`...)
	s.addBlock(out)
	return nil
}

func (s *geminiMessSink) generationConfig(g geminiGenConfig) error {
	s.gc = g
	return nil
}

func (s *geminiMessSink) tools(decls []gjson.Result, cfg geminiToolConfig) error {
	s.decls = decls
	s.tcfg = cfg
	return nil
}

func (s *geminiMessSink) unsupported(f geminiUnsupported) error {
	noteReqDrop(s.dir, string(f))
	return nil
}

// finish 组装 Messages 请求体。
func (s *geminiMessSink) finish() ([]byte, error) {
	gc := s.gc.raw
	// 逐项丢弃计数（目标协议无载体）。判定口径与两个既有发射器逐字一致：
	// `Exists() && Type != Null`（`null` 不算客户端要求）。
	for _, f := range []struct {
		key gjson.Result
		val geminiUnsupported
	}{
		{gc.Get("temperature"), geminiUnsupTemperature},
		{gc.Get("topP"), geminiUnsupTopP},
		{gc.Get("topK"), geminiUnsupTopK},
		{gc.Get("candidateCount"), geminiUnsupCandidateCount},
		{gc.Get("seed"), geminiUnsupSeed},
		{gc.Get("presencePenalty"), geminiUnsupPresencePenalty},
		{gc.Get("frequencyPenalty"), geminiUnsupFrequencyPenalty},
		{gc.Get("responseModalities"), geminiUnsupResponseModalities},
		{gc.Get("imageConfig"), geminiUnsupImageConfig},
	} {
		if f.key.Exists() && f.key.Type != gjson.Null {
			_ = s.unsupported(f.val)
		}
	}
	if tc := gc.Get("thinkingConfig"); tc.IsObject() {
		if it := tc.Get("includeThoughts"); it.Exists() && it.Type == gjson.True {
			// `display`（summarized/omitted）是另一维，本切片不映射；请求面
			// 唯一的落点是 thinking 的开启与否（计数同口径）。
			_ = s.unsupported(geminiUnsupIncludeThoughts)
		}
	}
	s.closeMessage()
	// max_tokens 是 **必填**：走 maxTokensField（非法/缺失 → 4096）。直接调
	// validMaxTokens 会拿到 (0,false) 并写出 `max_tokens:0`（spec §4.2 硬线）。
	maxTok, _ := maxTokensField(gc.Get("maxOutputTokens"))

	out := make([]byte, 0, len(s.msgs)+512)
	out = append(out, `{"max_tokens":`...)
	out = appendInt64(out, maxTok)
	// messages 是**必填且非空**（`minItems: 1`）：`contents` 非空但整轮无可承载
	// part（例如只有 `fileData`）会得到空数组 ⇒ 上游 400，且错误信息不含哪个
	// 字段被丢。这里本地判死：走 errGeminiRequest（proxy 侧 400 INVALID_ARGUMENT，
	// 与"非法请求体"同一信封），比"把空数组发给上游再换回一个 400"更可诊断。
	if len(s.msgs) == 0 {
		return nil, errGeminiRequest
	}
	out = append(out, `,"messages":[`...)
	out = append(out, s.msgs...)
	out = append(out, ']')
	first := false // max_tokens / messages 已消费前导位置
	if s.model.Type == gjson.String {
		out = appendField(out, &first, "model", s.model.Raw)
	}
	if v := geminiMessOutputConfig(gc, s.dir); v != "" {
		out = appendField(out, &first, "output_config", v)
	}
	if v := geminiMessStopSequences(gc.Get("stopSequences")); v != "" {
		out = appendField(out, &first, "stop_sequences", v)
	}
	if len(s.sysTexts) > 0 {
		out = appendField(out, &first, "system", foldSystemTexts(tgtMess, s.sysTexts))
	}
	if v := geminiMessThinking(rawNumber(gc.Get("thinkingConfig.thinkingBudget")), maxTok, s.dir); v != "" {
		out = appendField(out, &first, "thinking", v)
	}
	if v := geminiMessToolChoice(s.tcfg, s.dir); v != "" {
		out = appendField(out, &first, "tool_choice", v)
	}
	if v := geminiMessTools(s.decls, s.dir); v != "" {
		out = appendField(out, &first, "tools", v)
	}
	return append(out, '}'), nil
}

// addBlock 把一个内容块并入**当前打开**的消息；角色变了才收尾并开新元素
// （§4.2 的「相邻同 role 合并」：轮边界不强制切断，只有角色变化才切）。
func (s *geminiMessSink) addBlock(block []byte) {
	if !s.open || s.asst != s.turnAsst {
		s.closeMessage()
		s.sep()
		s.msgs = append(s.msgs, `{"content":[`...)
		s.open, s.asst, s.nblocks = true, s.turnAsst, 0
	}
	if s.nblocks > 0 {
		s.msgs = append(s.msgs, ',')
	}
	s.nblocks++
	s.msgs = append(s.msgs, block...)
}

// closeMessage 收尾当前消息（content 先、role 后：与既有 mess 发射器
// `appendAssistantTurn` / `appendToolResult` 的字节序一致）。
func (s *geminiMessSink) closeMessage() {
	if !s.open {
		return
	}
	s.msgs = append(s.msgs, `],"role":`...)
	if s.asst {
		s.msgs = append(s.msgs, `"assistant"}`...)
	} else {
		s.msgs = append(s.msgs, `"user"}`...)
	}
	s.open = false
}

// sep 元素间逗号。
func (s *geminiMessSink) sep() {
	if s.n > 0 {
		s.msgs = append(s.msgs, ',')
	}
	s.n++
}

// geminiMessOutputConfig generationConfig 的结构化输出 → `output_config.format`。
//
//   - 客户端没要 JSON（mimeType 不是 application/json）⇒ 不写；
//   - 要 JSON 但**没有任何 schema 载体** ⇒ 计数 `responseSchema` + 不写：Mess
//     的 `format` 只有 `{"type":"json_schema","schema":…}` 一种形态（GA 类型
//     无 `name`/`strict`），没有 chat 的 `json_object` 等价物，产出缺 schema 的
//     形态是本仓自己判非法的写法；
//   - 有 schema ⇒ `{"format":{"schema":<清洗>,"type":"json_schema"}}`（清洗唯一
//     实现 geminiSchemaJSON，键有界）。
func geminiMessOutputConfig(gc gjson.Result, dir domain.ProtocolConvert) string {
	switch kind, schema := geminiSchemaCarrier(gc, dir); kind {
	case geminiSchemaNoSchema:
		noteReqDrop(dir, string(geminiUnsupResponseSchema))
		return ""
	case geminiSchemaPresent:
		return `{"format":{"schema":` + string(geminiSchemaJSON(schema, dir)) + `,"type":"json_schema"}}`
	}
	return ""
}

// geminiMessThinking thinkingConfig.thinkingBudget → Mess 的 `thinking` 值
// （"" = 不写该键）。
//
// 官方约束（spec §3）：`budget_tokens` **至少 1024**，且「thinking tokens count
// toward your max_tokens limit」⇒ 上限是 `max_tokens-1`（必须给正文留位）。
// 故 B = clamp(budget, 1024, max_tokens-1)；区间为空（`max_tokens ≤ 1024`）时
// 无法承载 ⇒ 不发 + 计数 `thinkingBudget`（§4.5 新键）。
//
// 不复用 reasoning.go 的 thinkingValue：它把 effort 映成表值再与 max_tokens 二次
// 取整（spec §11#5 已裁决"两次取整"不适合本方向——客户端给的是确切预算）。
// `budget ≤ 0` 是 Gemini 的"关闭思考"语义 ⇒ 不开启、不计数（没有信息丢失）。
func geminiMessThinking(raw string, maxTokens int64, dir domain.ProtocolConvert) string {
	if raw == "" {
		return ""
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f <= 0 {
		return ""
	}
	if maxTokens <= geminiMessThinkingFloor {
		// 区间 [1024, max_tokens-1] 为空：无法承载。
		noteReqDrop(dir, string(geminiUnsupThinkingBudget))
		return ""
	}
	b := int64(f)
	if b < geminiMessThinkingFloor {
		b = geminiMessThinkingFloor
	}
	if hi := maxTokens - 1; b > hi {
		b = hi
	}
	out := make([]byte, 0, 48)
	out = append(out, `{"budget_tokens":`...)
	out = appendInt64(out, b)
	return string(append(out, `,"type":"enabled"}`...))
}

// geminiMessStopSequences stopSequences → `stop_sequences`（**不截断**）。
//
// 不得复用 geminiStopSequences：它硬编码 chat 的 `maxChatStop=4` 并在超出时计
// `stop_truncated`。Mess 的 `stop_sequences` 没有那 4 条上限（具体上限本机无法
// 查证，见 spec §3 的 UNVERIFIED 清单）——凭空截断会静默改变语义。
func geminiMessStopSequences(seq gjson.Result) string {
	if !seq.IsArray() {
		return ""
	}
	items := seq.Array()
	if len(items) == 0 {
		return ""
	}
	out := make([]byte, 0, len(items)*8)
	out = append(out, '[')
	for i, it := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, it.Raw...)
	}
	return string(append(out, ']'))
}

// geminiMessToolChoice toolConfig → Mess 的 `tool_choice`。
//
// AUTO→`{"type":"auto"}`、NONE→`{"type":"none"}`、ANY+单名单 ⇒ 收窄成
// `{"name":X,"type":"tool"}`；ANY+多名单 ⇒ `{"type":"any"}` + 计数
// `allowedFunctionNames`（Mess 只能表达"必须调用某个工具"，具体名单只能收窄到
// 单值时表达）。空名单/非数组没有可表达的信息 ⇒ 退化成语义等价的 `any` 不计数
// （与 T2a 的 P7 评审 #2 同口径）。
func geminiMessToolChoice(cfg geminiToolConfig, dir domain.ProtocolConvert) string {
	mode, names := geminiCallMode(cfg.raw)
	switch mode {
	case geminiCallAuto:
		return `{"type":"auto"}`
	case geminiCallNone:
		return `{"type":"none"}`
	case geminiCallAny:
		if names.IsArray() && len(names.Array()) == 1 {
			return `{"name":` + names.Array()[0].Raw + `,"type":"tool"}`
		}
		if names.IsArray() && len(names.Array()) > 1 {
			noteReqDrop(dir, string(geminiUnsupAllowedFunctionNames))
		}
		return `{"type":"any"}`
	}
	return ""
}

// geminiMessTools 扁平化的 functionDeclarations → Mess 的 `tools[]`（每个声明一条
// `{"description":…,"input_schema":…,"name":…}`；不发 `type:"custom"`——那是
// 客户端自带 schema 的形态，不是本网关能声明的）。
func geminiMessTools(decls []gjson.Result, dir domain.ProtocolConvert) string {
	if len(decls) == 0 {
		return ""
	}
	out := make([]byte, 0, 128)
	for _, d := range decls {
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, '{')
		fnFirst := true
		if desc := d.Get("description"); desc.Type == gjson.String {
			out = appendField(out, &fnFirst, "description", desc.Raw)
		}
		// `input_schema` 是**必填**（官方 `tools[]` 定义）：零参 gemini 工具
		// （`{"name":"now"}`，没有 `parameters`）必须发 `{"type":"object"}`，
		// 缺键会被 Anthropic 400。空 schema 用包内既有的 `emptyObjectSchema`
		// （`toolschema.go` 的 mess 方言求值器对"源侧无 schema"的落点，注释
		// 「无参工具最常见」）——与同仓 `chat→mess`/`resp→mess` 的产物逐字一致。
		params := d.Get("parameters")
		schema := emptyObjectSchema
		if params.IsObject() {
			// schema 清洗与两个既有目标同一实现（键有界，见 geminiSchemaJSON）。
			schema = geminiSchemaJSON(params, dir)
		}
		out = appendField(out, &fnFirst, "input_schema", string(schema))
		out = appendField(out, &fnFirst, "name", d.Get("name").Raw)
		out = append(out, '}')
	}
	return "[" + string(out) + "]"
}
