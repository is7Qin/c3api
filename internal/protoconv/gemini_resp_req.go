// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// geminiToRespRequest 客户端 Gemini GenerateContentRequest → OpenAI Responses
// 请求（spec gemini-to-resp §4.3 逐行表）。
//
// T2a 结构（spec §2.1）：**唯一**映射遍历在 `walkGeminiRequest`（gemini_in.go），
// 本文件只是 resp 目标的发射器——与 chat 发射器（gemini_chat_req.go）共用同一
// 份遍历、同一份 call id 配对（geminiCallIDs）、同一份 schema 清洗
// （geminiSchemaJSON）、同一份 system 折叠（appendSystemFold）。
//
// 与 chat 目标的关键差异（matrix D4 + §4.3）：
//   - 工具结果有真载体：`functionResponse` → 独立 `function_call_output` 项，
//     `call_id` **必须**指向既有调用 ⇒ 孤儿响应丢弃 + 计数（chat 侧自造 id）；
//   - 无停止序列 / 候选数 / topK 载体 ⇒ 计数；
//   - 思考走 `reasoning.effort` + `summary:"auto"`，开启时 temperature/top_p 不写
//     （二者与 reasoning 互斥，写了上游按 400 处理）。
func geminiToRespRequest(body []byte) ([]byte, error) {
	s := &geminiRespSink{
		dir:   domain.ProtocolConvertGeminiToResp,
		model: gjson.GetBytes(body, "model"),
	}
	if err := walkGeminiRequest(body, s); err != nil {
		return nil, err
	}
	return s.finish()
}

// geminiRespPart 待写入 message item 的一个内容部件（只在构造期存活；raw 是已
// 编码好的部件字节，含外层 { }）。
type geminiRespPart struct {
	raw []byte
}

// geminiRespSink gemini 请求 → Responses 请求的发射器。
//
// 顶层键按字母序写出：input / instructions / max_output_tokens / model /
// reasoning / temperature / text / tool_choice / tools / top_p（字节 golden 钉住）。
type geminiRespSink struct {
	dir   domain.ProtocolConvert
	model gjson.Result

	sysTexts []string        // systemInstruction 文本片段（finish 时折叠成 instructions）
	gc       geminiGenConfig // generationConfig（finish 时统一发射）
	decls    []gjson.Result  // 扁平化的 functionDeclarations
	tcfg     geminiToolConfig

	items []byte // input[] 元素拼接（不含外层 [ ]）
	n     int    // 已写出项数（决定前导逗号）
	ids   geminiCallIDs

	// 当前轮
	assistant bool
	parts     []geminiRespPart // 当前轮的 message 部件（相邻同 role 合并成一个 item）
}

// --- geminiReqSink 实现 ---

func (s *geminiRespSink) systemPart(v gjson.Result) error {
	s.sysTexts = append(s.sysTexts, v.Raw)
	return nil
}

func (s *geminiRespSink) beginTurn(role string) error {
	s.assistant = role == "model"
	s.parts = nil
	return nil
}

func (s *geminiRespSink) endTurn() error {
	s.flushMessage()
	s.parts = nil
	return nil
}

func (s *geminiRespSink) textPart(v gjson.Result) error {
	// thought:true 的历史 part 已在遍历层计数，这里仍按文本发出（与 T1 同口径：
	// 计数但不丢内容）。
	s.parts = append(s.parts, geminiRespPart{
		raw: appendRespTextPart(nil, v.Raw, row{ann: s.assistant}),
	})
	return nil
}

func (s *geminiRespSink) inlineData(mime string, data gjson.Result) error {
	url := "data:" + mime + ";base64," + data.Str
	out := make([]byte, 0, len(url)+32)
	if strings.HasPrefix(mime, "image/") {
		out = append(out, `{"image_url":`...)
		out = appendJSONString(out, url)
		out = append(out, `,"type":"input_image"}`...)
	} else {
		// 非图片 inlineData 在 resp 有载体（input_file.file_data）：不丢。
		out = append(out, `{"file_data":`...)
		out = appendJSONString(out, url)
		out = append(out, `,"type":"input_file"}`...)
	}
	s.parts = append(s.parts, geminiRespPart{raw: out})
	return nil
}

func (s *geminiRespSink) fileData(_ string, uri string) error {
	if !isHTTPURL(uri) {
		// fileData 只认 http(s)（resp 的 file_url 是普通 URL）；Google 的
		// `files/...` 句柄不跨协议（matrix D4「file 句柄永不跨协议」）。
		return s.unsupported(geminiUnsupFileData)
	}
	out := make([]byte, 0, len(uri)+32)
	out = append(out, `{"file_url":`...)
	out = appendJSONString(out, uri)
	out = append(out, `,"type":"input_file"}`...)
	s.parts = append(s.parts, geminiRespPart{raw: out})
	return nil
}

func (s *geminiRespSink) functionCall(name string, args gjson.Result) error {
	if !s.assistant {
		// 官方只允许 functionCall 出现在 model 轮（与 T1 同口径：计数后丢弃）。
		return s.unsupported(geminiUnsupFunctionCall)
	}
	fn := geminiCallName(name)
	id := s.ids.next(fn)
	// 工具调用是**独立 item**（不能塞进 message item 的 content）。不写 id：
	// resp 的 function_call.id 是项 id（必须 `fc_` 前缀），而 call_id 才是配对键
	// （chat_resp.go:249-253 的既有裁决）。
	s.flushMessage()
	s.sep()
	s.items = append(s.items, `{"arguments":`...)
	s.items = append(s.items, wrapArgsString(args)...)
	s.items = append(s.items, `,"call_id":`...)
	s.items = appendJSONString(s.items, id)
	s.items = append(s.items, `,"name":`...)
	s.items = append(s.items, name...) // 原始字面量（转义不规范化）
	s.items = append(s.items, `,"type":"function_call"}`...)
	return nil
}

func (s *geminiRespSink) functionResponse(name string, response gjson.Result) error {
	if s.assistant {
		// model 轮里的 functionResponse 是非规范形态（与 T1 同口径）。
		return s.unsupported(geminiUnsupFunctionResponse)
	}
	id, ok := s.ids.match(geminiCallName(name))
	if !ok {
		// 孤儿响应：resp 的 call_id 必须指向既有调用，不能自造（matrix §5.1）
		// ⇒ 丢弃 + 计数。伪造一个 function_call 会让模型以为调用发生过。
		return s.unsupported(geminiUnsupFunctionResponse)
	}
	s.flushMessage()
	s.sep()
	body := `""`
	if r := response; r.Exists() && r.Raw != "" {
		body = marshalRaw(r) // 紧凑 JSON 文本作为 output 字符串（保真）
	}
	s.items = appendToolResult(s.items, tgtResp, string(appendJSONString(nil, id)), body, true)
	return nil
}

func (s *geminiRespSink) generationConfig(g geminiGenConfig) error {
	s.gc = g
	return nil
}

func (s *geminiRespSink) tools(decls []gjson.Result, cfg geminiToolConfig) error {
	s.decls = decls
	s.tcfg = cfg
	return nil
}

func (s *geminiRespSink) unsupported(f geminiUnsupported) error {
	noteReqDrop(s.dir, string(f))
	return nil
}

// finish 组装 Responses 请求体。
func (s *geminiRespSink) finish() ([]byte, error) {
	gc := s.gc.raw
	// 逐项丢弃计数（目标 resp 无载体）。判定口径与 T1 逐字一致：
	// `Exists() && Type != Null`。
	for _, f := range []struct {
		key gjson.Result
		val geminiUnsupported
	}{
		{gc.Get("topK"), geminiUnsupTopK},
		{gc.Get("candidateCount"), geminiUnsupCandidateCount},
		{gc.Get("stopSequences"), geminiUnsupStopSequences},
		{gc.Get("responseModalities"), geminiUnsupResponseModalities},
		{gc.Get("imageConfig"), geminiUnsupImageConfig},
	} {
		if f.key.Exists() && f.key.Type != gjson.Null {
			_ = s.unsupported(f.val)
		}
	}

	first := true
	out := make([]byte, 0, 256)
	out = append(out, '{')
	if !first {
		out = append(out, ',')
	}
	first = false
	out = append(out, `"input":[`...)
	out = append(out, s.items...)
	out = append(out, ']')
	if len(s.sysTexts) > 0 {
		out = appendField(out, &first, "instructions", foldSystemTexts(tgtResp, s.sysTexts))
	}
	if v := rawNumber(gc.Get("maxOutputTokens")); v != "" {
		out = appendField(out, &first, "max_output_tokens", v)
	}
	if s.model.Type == gjson.String {
		out = appendField(out, &first, "model", s.model.Raw)
	}
	// 思考：thinkingBudget → reasoning.effort + summary:"auto"（chat 侧
	// reasoning_effort 的同义目标；summary 是 resp 的必填观感字段）。
	reasoning := gc.Get("thinkingConfig.thinkingBudget")
	if v := rawNumber(reasoning); v != "" {
		if effort := geminiBudgetToEffort(v); effort != "" {
			out = appendField(out, &first, "reasoning",
				`{"effort":"`+effort+`","summary":"auto"}`)
		}
	}
	if tc := gc.Get("thinkingConfig"); tc.IsObject() {
		if it := tc.Get("includeThoughts"); it.Exists() && it.Type == gjson.True {
			// resp 的思考摘要由 reasoning.summary 决定，includeThoughts 无独立
			// 载体（与 chat 侧同口径：计数）。
			_ = s.unsupported(geminiUnsupIncludeThoughts)
		}
	}
	// temperature / top_p 与 reasoning 互斥（chat_resp.go:135-145 的全目标同口径：
	// 目标协议开了 reasoning 就不写采样参数，写了上游 400）。
	reasoningOn := reasoning.Type == gjson.Number
	if v := rawNumber(gc.Get("temperature")); v != "" {
		if reasoningOn {
			_ = s.unsupported(geminiUnsupTemperature)
		} else {
			out = appendField(out, &first, "temperature", v)
		}
	}
	if v := geminiRespTextFormat(gc, s.dir); v != "" {
		out = appendField(out, &first, "text", v)
	}
	if v := geminiRespToolChoice(s.tcfg, s.dir); v != "" {
		out = appendField(out, &first, "tool_choice", v)
	}
	if v := geminiToolsResp(s.decls, s.dir); v != "" {
		out = appendField(out, &first, "tools", v)
	}
	if v := rawNumber(gc.Get("topP")); v != "" {
		if reasoningOn {
			_ = s.unsupported(geminiUnsupTopP)
		} else {
			out = appendField(out, &first, "top_p", v)
		}
	}
	out = append(out, '}')
	return out, nil
}

// flushMessage 当前轮的文本/图片部件 → 一个 message item（相邻同 role 合并，
// 与 §4.3 的"相邻同 role 合并进一个 message item"一致）。
func (s *geminiRespSink) flushMessage() {
	if len(s.parts) == 0 {
		return
	}
	s.sep()
	s.items = append(s.items, `{"content":[`...)
	for i, p := range s.parts {
		if i > 0 {
			s.items = append(s.items, ',')
		}
		s.items = append(s.items, p.raw...)
	}
	s.items = append(s.items, `],"role":`...)
	if s.assistant {
		s.items = append(s.items, `"assistant"`...)
	} else {
		s.items = append(s.items, `"user"`...)
	}
	s.items = append(s.items, `,"type":"message"}`...)
	s.parts = nil
}

// sep 项间逗号。
func (s *geminiRespSink) sep() {
	if s.n > 0 {
		s.items = append(s.items, ',')
	}
	s.n++
}

// geminiRespTextFormat generationConfig 的结构化输出 → resp 的 text.format。
//
//   - 无 schema ⇒ `{"format":{"type":"json_object"}}`
//   - 有 schema ⇒ `{"format":{"name":"response","schema":<清洗>,"strict":false,
//     "type":"json_schema"}}`（strict:false：Gemini 的 responseSchema 不是严格
//     模式语义，声明 strict:true 会让上游对 `nullable`/`propertyOrdering` 之类
//     的宽容形态报错）
//
// schema 清洗走**同一**实现 geminiSchemaJSON（键有界，见其注释）。
func geminiRespTextFormat(gc gjson.Result, dir domain.ProtocolConvert) string {
	if gc.Get("responseMimeType").Str != "application/json" {
		return ""
	}
	primary := gc.Get("responseSchema")
	alt := gc.Get("responseJsonSchema")
	schema := primary
	switch {
	case schema.IsObject():
		if alt.Exists() && alt.Type != gjson.Null {
			noteReqDrop(dir, string(geminiUnsupResponseJsonSchema))
		}
	case alt.IsObject():
		schema = alt
	default:
		if alt.Exists() && alt.Type != gjson.Null {
			noteReqDrop(dir, string(geminiUnsupResponseJsonSchema))
		}
		return `{"format":{"type":"json_object"}}`
	}
	return `{"format":{"name":"response","schema":` + string(geminiSchemaJSON(schema, dir)) +
		`,"strict":false,"type":"json_schema"}}`
}

// geminiRespToolChoice toolConfig → resp 的 tool_choice。
//
// AUTO→"auto"、NONE→"none"、ANY→`{"type":"function","name":X}`（单名单）或
// "required"（多名单/无名单，名单本身 count 掉——resp 只能表达"必须调用某个
// 工具"，具体名单只能收窄到单值时表达）。
func geminiRespToolChoice(cfg geminiToolConfig, dir domain.ProtocolConvert) string {
	fc := cfg.raw.Get("functionCallingConfig")
	if !fc.IsObject() {
		return ""
	}
	switch fc.Get("mode").Str {
	case "AUTO":
		return `"auto"`
	case "NONE":
		return `"none"`
	case "ANY":
		names := fc.Get("allowedFunctionNames")
		if names.IsArray() && len(names.Array()) == 1 {
			return `{"type":"function","name":` + names.Array()[0].Raw + `}`
		}
		if names.Exists() && names.Type != gjson.Null {
			noteReqDrop(dir, string(geminiUnsupAllowedFunctionNames))
		}
		return `"required"`
	}
	return ""
}

// geminiToolsResp 扁平化的 functionDeclarations → resp 的 tools[]（flat：
// 每个声明一条 `{"description":…,"name":…,"parameters":…,"type":"function"}`）。
func geminiToolsResp(decls []gjson.Result, dir domain.ProtocolConvert) string {
	if len(decls) == 0 {
		return ""
	}
	out := make([]byte, 0, 128)
	for _, d := range decls {
		if len(out) > 0 {
			out = append(out, ',')
		}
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
		fn = appendField(fn, &fnFirst, "type", `"function"`)
		fn = append(fn, '}')
		out = append(out, fn...)
	}
	return "[" + string(out) + "]"
}

// isHTTPURL fileData.fileUri 是否是可搬运的普通 URL（resp 的 file_url 载体）。
func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}
