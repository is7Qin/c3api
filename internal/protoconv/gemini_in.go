// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// errGeminiRequest 客户端 Gemini 请求体的**唯一**校验哨兵（spec §4.5：请求面
// 必须拒绝未知 role / 空 contents / 空 part / 非法 systemInstruction）。
// proxy 侧对它的反应是 400 INVALID_ARGUMENT（google 信封）——与"方向未接线"
// 的 ErrUnsupportedDirection 严格区分（调用方靠 errors.Is 判定，禁止字符串匹配）。
var errGeminiRequest = errors.New("invalid gemini request")

// geminiPartKinds part 联合的合法成员（AI Studio Part 的子集；未知键一律不算
// part 内容——`{}` 与 `{"foo":1}` 都会被上游拒，故按非法处理）。
//
// thought / thoughtSignature 是"同 part 上的注解键"而不是独立 part 类型：它们
// 出现在某个内容 part 旁边时，part 本身仍是合法的（值由映射层丢弃 + 计数）。
var geminiPartKinds = [...]string{
	"text", "inlineData", "fileData", "functionCall", "functionResponse",
	"executableCode", "codeExecutionResult",
}

// validateGeminiRequest 只做**校验**，不做映射：映射值的唯一来源是
// `walkGeminiRequest` 的遍历 + 各目标发射器（同一字段两处解码必然漂移，
// spec §4.5）。校验与映射是两次读取（请求体最多 64 MiB，json.Valid + gjson
// 各扫一遍，与全仓其它方向同构），本文件顶部不变量仍然成立：**只校验一次**，
// 遍历层不再重复做形态校验。
//
// 拒绝清单（每条都对应一个"上游会 400 但我们能更早、更准地报"的形态）：
//   - 顶层不是 JSON 对象；
//   - contents 缺失/为空数组（Gemini 要求至少一轮对话）；
//   - contents[i] 不是对象、role 不是 user/model（缺省 = user，与官方一致）；
//   - contents[i].parts 缺失/为空数组/含空对象/含非对象/含未知 part 成员；
//   - part 内已知键的类型不符（text 必须是字符串等）；
//   - systemInstruction 不是 `{"parts":[{"text":…}]}` 形态；
//   - generationConfig / tools / safetySettings / toolConfig 的类型不符。
func validateGeminiRequest(body []byte) error {
	if !json.Valid(body) {
		return fmt.Errorf("%w: body is not valid JSON", errGeminiRequest)
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return fmt.Errorf("%w: body must be a JSON object", errGeminiRequest)
	}
	contents := root.Get("contents")
	if !contents.IsArray() || len(contents.Array()) == 0 {
		return fmt.Errorf("%w: contents must be a non-empty array", errGeminiRequest)
	}
	for i, c := range contents.Array() {
		if err := validateGeminiContent(c, i); err != nil {
			return err
		}
	}
	if si := root.Get("systemInstruction"); si.Exists() && si.Type != gjson.Null {
		if err := validateGeminiSystemInstruction(si); err != nil {
			return err
		}
	}
	if gc := root.Get("generationConfig"); gc.Exists() && gc.Type != gjson.Null {
		if err := validateGeminiGenerationConfig(gc); err != nil {
			return err
		}
	}
	for _, key := range [...]string{"tools", "safetySettings"} {
		if v := root.Get(key); v.Exists() && v.Type != gjson.Null && !v.IsArray() {
			return fmt.Errorf("%w: %s must be an array", errGeminiRequest, key)
		}
	}
	if tc := root.Get("toolConfig"); tc.Exists() && tc.Type != gjson.Null && !tc.IsObject() {
		return fmt.Errorf("%w: toolConfig must be an object", errGeminiRequest)
	}
	if cc := root.Get("cachedContent"); cc.Exists() && cc.Type != gjson.Null && cc.Type != gjson.String {
		return fmt.Errorf("%w: cachedContent must be a string", errGeminiRequest)
	}
	return nil
}

// validateGeminiContent 单轮校验（role + parts）。
func validateGeminiContent(c gjson.Result, index int) error {
	if !c.IsObject() {
		return fmt.Errorf("%w: contents[%d] must be an object", errGeminiRequest, index)
	}
	if role := c.Get("role"); role.Exists() && role.Type != gjson.Null {
		if role.Type != gjson.String || (role.Str != "user" && role.Str != "model") {
			return fmt.Errorf("%w: contents[%d].role must be \"user\" or \"model\"", errGeminiRequest, index)
		}
	}
	parts := c.Get("parts")
	if !parts.IsArray() || len(parts.Array()) == 0 {
		return fmt.Errorf("%w: contents[%d].parts must be a non-empty array", errGeminiRequest, index)
	}
	for j, p := range parts.Array() {
		if err := validateGeminiPart(p, index, j); err != nil {
			return err
		}
	}
	return nil
}

// validateGeminiPart 单个 part 的联合合法性（空对象/未知成员/类型不符）。
func validateGeminiPart(p gjson.Result, contentIndex, partIndex int) error {
	if !p.IsObject() {
		return fmt.Errorf("%w: contents[%d].parts[%d] must be an object", errGeminiRequest, contentIndex, partIndex)
	}
	known := 0
	for _, kind := range geminiPartKinds {
		v := p.Get(kind)
		if !v.Exists() || v.Type == gjson.Null {
			continue
		}
		known++
		switch kind {
		case "text":
			if v.Type != gjson.String {
				return fmt.Errorf("%w: contents[%d].parts[%d].text must be a string", errGeminiRequest, contentIndex, partIndex)
			}
		case "inlineData", "fileData", "functionCall", "functionResponse", "executableCode", "codeExecutionResult":
			if !v.IsObject() {
				return fmt.Errorf("%w: contents[%d].parts[%d].%s must be an object", errGeminiRequest, contentIndex, partIndex, kind)
			}
			if kind == "inlineData" {
				if m := v.Get("mimeType"); m.Type != gjson.String {
					return fmt.Errorf("%w: contents[%d].parts[%d].inlineData.mimeType must be a string", errGeminiRequest, contentIndex, partIndex)
				}
				if d := v.Get("data"); d.Type != gjson.String {
					return fmt.Errorf("%w: contents[%d].parts[%d].inlineData.data must be a string", errGeminiRequest, contentIndex, partIndex)
				}
			}
			if kind == "functionCall" || kind == "functionResponse" {
				if n := v.Get("name"); n.Type != gjson.String {
					return fmt.Errorf("%w: contents[%d].parts[%d].%s.name must be a string", errGeminiRequest, contentIndex, partIndex, kind)
				}
			}
		}
	}
	if known == 0 {
		// 空对象（或只有未知键）：上游对 `{}` part 直接 400，本地提前拒。
		return fmt.Errorf("%w: contents[%d].parts[%d] is empty (no known part member)", errGeminiRequest, contentIndex, partIndex)
	}
	return nil
}

// validateGeminiSystemInstruction systemInstruction 是 **Content 对象**
// （`{"parts":[{"text":…}]}`），不是 message：形态错时上游报的错很难定位。
func validateGeminiSystemInstruction(si gjson.Result) error {
	if !si.IsObject() {
		return fmt.Errorf("%w: systemInstruction must be an object", errGeminiRequest)
	}
	parts := si.Get("parts")
	if !parts.IsArray() || len(parts.Array()) == 0 {
		return fmt.Errorf("%w: systemInstruction.parts must be a non-empty array", errGeminiRequest)
	}
	for j, p := range parts.Array() {
		if !p.IsObject() {
			return fmt.Errorf("%w: systemInstruction.parts[%d] must be an object", errGeminiRequest, j)
		}
		if t := p.Get("text"); t.Type != gjson.String {
			return fmt.Errorf("%w: systemInstruction.parts[%d].text must be a string", errGeminiRequest, j)
		}
	}
	return nil
}

// validateGeminiGenerationConfig 采样/上限/结构化输出/思考四组字段的类型门
// （类型错在 chat 侧会变成"上游把 42 当 temperature"的静默错配）。
func validateGeminiGenerationConfig(gc gjson.Result) error {
	if !gc.IsObject() {
		return fmt.Errorf("%w: generationConfig must be an object", errGeminiRequest)
	}
	for _, key := range [...]string{"temperature", "topP", "topK", "maxOutputTokens", "candidateCount", "seed", "presencePenalty", "frequencyPenalty"} {
		if v := gc.Get(key); v.Exists() && v.Type != gjson.Null && v.Type != gjson.Number {
			return fmt.Errorf("%w: generationConfig.%s must be a number", errGeminiRequest, key)
		}
	}
	if v := gc.Get("responseMimeType"); v.Exists() && v.Type != gjson.Null && v.Type != gjson.String {
		return fmt.Errorf("%w: generationConfig.responseMimeType must be a string", errGeminiRequest)
	}
	if v := gc.Get("responseSchema"); v.Exists() && v.Type != gjson.Null && !v.IsObject() {
		return fmt.Errorf("%w: generationConfig.responseSchema must be an object", errGeminiRequest)
	}
	if v := gc.Get("stopSequences"); v.Exists() && v.Type != gjson.Null {
		if !v.IsArray() {
			return fmt.Errorf("%w: generationConfig.stopSequences must be an array", errGeminiRequest)
		}
		for _, s := range v.Array() {
			if s.Type != gjson.String {
				return fmt.Errorf("%w: generationConfig.stopSequences must contain strings", errGeminiRequest)
			}
		}
	}
	if v := gc.Get("thinkingConfig"); v.Exists() && v.Type != gjson.Null {
		if !v.IsObject() {
			return fmt.Errorf("%w: generationConfig.thinkingConfig must be an object", errGeminiRequest)
		}
		if b := v.Get("thinkingBudget"); b.Exists() && b.Type != gjson.Null && b.Type != gjson.Number {
			return fmt.Errorf("%w: generationConfig.thinkingConfig.thinkingBudget must be a number", errGeminiRequest)
		}
		if b := v.Get("includeThoughts"); b.Exists() && b.Type != gjson.Null && b.Type != gjson.True && b.Type != gjson.False {
			return fmt.Errorf("%w: generationConfig.thinkingConfig.includeThoughts must be a boolean", errGeminiRequest)
		}
	}
	return nil
}

// --- T2a：唯一的 gemini 请求*映射*遍历（visitor）与每个目标一个发射器 ---

// geminiUnsupported 目标协议「无载体」字段的**固定枚举**（key 是常量事件值，
// 不是客户端字节）。
//
// 硬纪律（dropsink.go / P7b 评审 Critical）：计数键只能是固定事件值。字符串值
// 一律逐字等于 T1（gemini_to_chat）既有的 drop 键——既有断言零改动；Go 标识符
// 另起名（`geminiUnsup*`）是为了可读，不影响线上键。**禁止**在这里拼客户端
// 字符串（如 `"schema."+key`），否则包级 dropCounters 会被请求字节撑爆。
type geminiUnsupported string

const (
	geminiUnsupResponseJsonSchema    geminiUnsupported = "responseJsonSchema"
	geminiUnsupInlineData            geminiUnsupported = "inlineData"
	geminiUnsupFileData              geminiUnsupported = "fileData"
	geminiUnsupExecutableCode        geminiUnsupported = "executableCode"
	geminiUnsupCodeExecutionResult   geminiUnsupported = "codeExecutionResult"
	geminiUnsupVideoMetadata         geminiUnsupported = "videoMetadata"
	geminiUnsupURLContext            geminiUnsupported = "urlContext"
	geminiUnsupTopK                  geminiUnsupported = "topK"
	geminiUnsupThoughtSignature      geminiUnsupported = "thoughtSignature"
	geminiUnsupStopTruncated         geminiUnsupported = "stop_truncated"
	geminiUnsupSafetySettings        geminiUnsupported = "safetySettings"
	geminiUnsupResponseModalities    geminiUnsupported = "responseModalities"
	geminiUnsupPartsThought          geminiUnsupported = "parts_thought"
	geminiUnsupMediaResolution       geminiUnsupported = "mediaResolution"
	geminiUnsupIncludeThoughts       geminiUnsupported = "includeThoughts"
	geminiUnsupImageConfig           geminiUnsupported = "imageConfig"
	geminiUnsupGoogleSearchRetrieval geminiUnsupported = "googleSearchRetrieval"
	geminiUnsupGoogleSearch          geminiUnsupported = "googleSearch"
	geminiUnsupFunctionResponse      geminiUnsupported = "functionResponse"
	geminiUnsupFunctionCall          geminiUnsupported = "functionCall"
	geminiUnsupCodeExecution         geminiUnsupported = "codeExecution"
	geminiUnsupCachedContent         geminiUnsupported = "cachedContent"

	// 以下 4 个键**只有 T2a 的 resp 目标**用得到（T1 的键集合因此零变化）：
	//   - candidateCount：resp 无多候选载体（chat 侧 candidateCount→n 是同义映射，
	//     不计数）；
	//   - stopSequences：resp 无停止序列载体（chat 侧截断到 4 条，键 stop_truncated）；
	//   - allowedFunctionNames：toolConfig ANY + 多函数名 ⇒ resp 只能退化成
	//     `"required"`，名单丢失（spec §4.7 裁决：新增固定键，不拼客户端字节）；
	//   - temperature / top_p：思考开启时与 reasoning 不兼容 ⇒ 不写并计数
	//     （matrix §5.2；chat 侧 T1 仍原样透传，A1 硬线不许改）。
	geminiUnsupCandidateCount       geminiUnsupported = "candidateCount"
	geminiUnsupStopSequences        geminiUnsupported = "stopSequences"
	geminiUnsupAllowedFunctionNames geminiUnsupported = "allowedFunctionNames"
	geminiUnsupTemperature          geminiUnsupported = "temperature"
	geminiUnsupTopP                 geminiUnsupported = "top_p"

	// 以下 7 个键**只有 T2b 的 mess 目标**用得到（spec gemini-to-mess §4.5；
	// 前 5 个是请求面、后 2 个是响应面）。前三个目标（chat / resp）的键集合因此
	// 零变化——新增枚举值只加常量与本方向的发射点，不改既有计数行为（A1）：
	//   - thinkingBudget：mess 的 `budget_tokens` 必须 ∈ [1024, max_tokens)，
	//     `max_tokens ≤ 1024` 时无法承载 ⇒ 不发 thinking + 计数；
	//   - responseSchema：`responseMimeType=application/json` 但**没有任何 schema
	//     载体**（mess 没有 `json_object` 等价物）⇒ 客户端的"要 JSON"无载体。
	//     与 `responseJsonSchema` 语义不同：那是"另一份载体被丢"，这里是"要求的
	//     schema 根本不存在"；
	//   - seed / presencePenalty / frequencyPenalty：当前 GA 的
	//     `message_create_params.py` 字段全集里没有这三个参数（spec §3 版本绑定）；
	//   - server_tool_use：服务端工具块族（8 个块型）在 gemini 的 part 里无载体，
	//     统一落到这一个固定键（族键，不是每型一键——类型名由上游控制，拼进键会
	//     让包级计数表无界）；
	//   - citations：`citations_delta` 无载体（gemini 的 part 没有引文通道）。
	geminiUnsupThinkingBudget   geminiUnsupported = "thinkingBudget"
	geminiUnsupResponseSchema   geminiUnsupported = "responseSchema"
	geminiUnsupSeed             geminiUnsupported = "seed"
	geminiUnsupPresencePenalty  geminiUnsupported = "presencePenalty"
	geminiUnsupFrequencyPenalty geminiUnsupported = "frequencyPenalty"
	geminiUnsupServerToolUse    geminiUnsupported = "server_tool_use"
	geminiUnsupCitations        geminiUnsupported = "citations"
)

// geminiSchemaCarrierKind generationConfig 结构化输出载体的解析结果。
type geminiSchemaCarrierKind uint8

const (
	// geminiSchemaNone 客户端没要 JSON（responseMimeType 不是 application/json）。
	geminiSchemaNone geminiSchemaCarrierKind = iota
	// geminiSchemaNoSchema 要 JSON 但没有可承载的 schema ⇒ 目标退回
	// `{"type":"json_object"}`（`json_schema` 缺必填 schema 非法）。
	geminiSchemaNoSchema
	// geminiSchemaPresent 有 schema（优先级已选好，键有界清洗仍在调用方）。
	geminiSchemaPresent
)

// geminiSchemaCarrier generationConfig 结构化输出载体的**唯一实现**（chat 的
// `response_format` 与 resp 的 `text.format` 共用）：mimeType 门 + 双载体优先级
// （`responseSchema` 优先、其次 `responseJsonSchema`）+ 「另一份无载体 ⇒ 计数」。
//
// 只做语义解析，**不做字节格式化**：两个目标的
// `{"json_schema":{…},"type":"json_schema"}` / `{"format":{…}}` 外壳留给发射器
// （P6 A#2/B#2：此前两份逐字重复的判定逻辑）。
func geminiSchemaCarrier(gc gjson.Result, dir domain.ProtocolConvert) (geminiSchemaCarrierKind, gjson.Result) {
	if gc.Get("responseMimeType").Str != "application/json" {
		return geminiSchemaNone, gjson.Result{}
	}
	primary := gc.Get("responseSchema")
	alt := gc.Get("responseJsonSchema")
	switch {
	case primary.IsObject():
		// 两个载体同时出现：responseSchema 优先，另一份无载体 ⇒ 计数。
		if alt.Exists() && alt.Type != gjson.Null {
			noteReqDrop(dir, string(geminiUnsupResponseJsonSchema))
		}
		return geminiSchemaPresent, primary
	case alt.IsObject():
		return geminiSchemaPresent, alt
	default:
		// 连 JSON Schema 对象都不是（`true`/字符串/缺省）：无法承载 ⇒ 计数。
		if alt.Exists() && alt.Type != gjson.Null {
			noteReqDrop(dir, string(geminiUnsupResponseJsonSchema))
		}
		return geminiSchemaNoSchema, gjson.Result{}
	}
}

// geminiCallModeKind toolConfig.functionCallingConfig.mode 的归一形态。
type geminiCallModeKind uint8

const (
	// geminiCallUnspecified 缺失 / 非对象 / MODE_UNSPECIFIED ⇒ 不写 tool_choice。
	geminiCallUnspecified geminiCallModeKind = iota
	geminiCallAuto
	geminiCallNone
	geminiCallAny
)

// geminiCallMode toolConfig 的模式解析**唯一实现**（两个目标的 tool_choice 共用）。
// 第二个返回值是 `allowedFunctionNames` 原文（仅 ANY 有意义），供发射器判"能否
// 收窄成单个具体函数"。
//
// **计数与字节格式化不在这里**：多名单在 resp 无载体（计数
// `allowedFunctionNames` ⇒ `"required"`），而 chat 退化成 `"required"` 且不计数
// ——这是 T1 的冻结行为（A1 硬线），不能因为"统一"而改变输出字节。
func geminiCallMode(toolConfig gjson.Result) (geminiCallModeKind, gjson.Result) {
	fc := toolConfig.Get("functionCallingConfig")
	if !fc.IsObject() {
		return geminiCallUnspecified, gjson.Result{}
	}
	switch fc.Get("mode").Str {
	case "AUTO":
		return geminiCallAuto, gjson.Result{}
	case "NONE":
		return geminiCallNone, gjson.Result{}
	case "ANY":
		return geminiCallAny, fc.Get("allowedFunctionNames")
	}
	return geminiCallUnspecified, gjson.Result{}
}

// geminiReqSink gemini 请求**映射遍历**的接收方：一个目标协议一个发射器
// （`geminiChatSink` / `geminiRespSink`）。遍历只负责结构与顺序，目标差异
// （有无载体、计数键）全在发射器里——这是"三个目标各自的映射遍历"收敛成的
// 那一份遍历（spec §2.1）。
//
// 约定（实现者必读）：
//   - `name` 参数是**原始 JSON 字符串字面量**（含引号，gjson `.Raw` 零拷贝）。
//     发射器需要解码值时用 `geminiCallName`；需要写出名字时直接拼 Raw——
//     这样 `\u0067et_weather` 这类转义不会被规范化，输出与 T1 逐字节相同。
//   - `unsupported` 只表达「所有目标协议都没有载体」的构造（可执行代码、思考
//     签名、宿主工具……）；某目标**单独**无载体的字段（如 chat 的 inlineData
//     非图/assistant 图片）由该发射器在 `inlineData` 等方法内部自判并计数。
//   - `finish` 不由遍历调用：遍历返回后由调用方取产物（`walkGeminiRequest` 只
//     走结构、不持输出）。
type geminiReqSink interface {
	// systemPart systemInstruction.parts[].text（每个文本 part 一次），顺序即
	// 输入顺序。
	systemPart(v gjson.Result) error
	// beginTurn 一轮对话开始：role ∈ {"user","model"}（缺省已归一为 user）。
	beginTurn(role string) error
	// endTurn 一轮对话结束（发射器在这里收尾当前轮的缓冲）。
	endTurn() error
	// textPart 文本 part。
	textPart(v gjson.Result) error
	// inlineData inlineData part（mimeType 已校验为字符串；data 给原始字面量）。
	inlineData(mime string, data gjson.Result) error
	// fileData fileData part（mimeType/fileUri；缺失字段为空串）。
	fileData(mime, uri string) error
	// functionCall model 轮的 functionCall（name 见接口约定）。
	functionCall(name string, args gjson.Result) error
	// functionResponse user 轮的 functionResponse（name 见接口约定）。
	functionResponse(name string, response gjson.Result) error
	// generationConfig generationConfig 的原始字面量 + 存在位（不解码）。
	generationConfig(g geminiGenConfig) error
	// tools 扁平化后的 functionDeclarations（按出现序）+ toolConfig。
	tools(decls []gjson.Result, cfg geminiToolConfig) error
	// unsupported 所有目标协议都无载体的构造（固定枚举键）。
	unsupported(f geminiUnsupported) error
	// finish 产物字节（由调用方在遍历后取，不在遍历内调用）。
	finish() ([]byte, error)
}

// geminiGenConfig generationConfig 的映射面：只持**原始字面量 + 存在位**，
// 不在这里解码（同一字段两处解码必然漂移，见 gemini_in.go 顶部注释）。
type geminiGenConfig struct {
	raw     gjson.Result // generationConfig 原始对象（缺失 → 零值 Result）
	present bool         // 键存在且非 null
}

// geminiToolConfig 同 geminiGenConfig：toolConfig 原始字面量 + 存在位。
type geminiToolConfig struct {
	raw     gjson.Result
	present bool
}

// geminiCallName part 的 name 原始字面量 → 配对用的解码名（见接口约定）。
//
// 无转义（绝大多数输入）→ 去引号切片，零分配；含转义 → gjson 解码一次。
// 校验已保证 name 必为字符串字面量（gemini_in.go validateGeminiPart）。
func geminiCallName(raw string) string {
	if len(raw) < 2 || raw[0] != '"' {
		return raw
	}
	body := raw[1 : len(raw)-1]
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' {
			return gjson.Parse(raw).Str
		}
	}
	return body
}

// walkGeminiRequest 客户端 Gemini 请求体的**唯一**映射遍历（spec §2.1）：
// 校验一次（validateGeminiRequest）+ 结构遍历一次，把每个可映射构造交给 sink。
//
// 如实陈述（spec §2.1）：校验与映射是两次读取，与全仓其它格式同构；本切片
// 消除的是**三个目标各自**的映射遍历，不是"一次读完所有东西"。
func walkGeminiRequest[S geminiReqSink](body []byte, sink S) error {
	if err := validateGeminiRequest(body); err != nil {
		return err
	}
	root := gjson.ParseBytes(body)
	if si := root.Get("systemInstruction"); si.IsObject() {
		var err error
		si.Get("parts").ForEach(func(_, p gjson.Result) bool {
			if t := p.Get("text"); t.Type == gjson.String {
				err = sink.systemPart(t)
			}
			return err == nil
		})
		if err != nil {
			return err
		}
	}
	var werr error
	root.Get("contents").ForEach(func(_, c gjson.Result) bool {
		role := c.Get("role").Str
		if role != "model" {
			role = "user" // 缺省 = user（validate 已保证只有 user/model 两个值）
		}
		if werr = sink.beginTurn(role); werr != nil {
			return false
		}
		c.Get("parts").ForEach(func(_, p gjson.Result) bool {
			werr = walkGeminiPart(p, sink)
			return werr == nil
		})
		if werr != nil {
			return false
		}
		werr = sink.endTurn()
		return werr == nil
	})
	if werr != nil {
		return werr
	}
	// 顶层保留键：safetySettings / cachedContent 在所有目标协议都无载体。
	// 判定按**键存在**（与 T1 的 root.ForEach 逐字一致：`null` 也计一次）。
	root.ForEach(func(k, _ gjson.Result) bool {
		switch {
		case gjsonKeyEq(k, "safetySettings"):
			_ = sink.unsupported(geminiUnsupSafetySettings)
		case gjsonKeyEq(k, "cachedContent"):
			_ = sink.unsupported(geminiUnsupCachedContent)
		}
		return true
	})
	gc := root.Get("generationConfig")
	if err := sink.generationConfig(geminiGenConfig{
		raw:     gc,
		present: gc.Exists() && gc.Type != gjson.Null,
	}); err != nil {
		return err
	}
	tc := root.Get("toolConfig")
	return walkGeminiTools(root.Get("tools"), configOrAbsent(tc), sink)
}

// configOrAbsent toolConfig 的映射面（存在位与 generationConfig 同口径）。
func configOrAbsent(tc gjson.Result) geminiToolConfig {
	return geminiToolConfig{raw: tc, present: tc.Exists() && tc.Type != gjson.Null}
}

// walkGeminiTools tools[] → 扁平化的 functionDeclarations 序列 + 宿主工具计数。
//
// 形状过滤与 T1 的 geminiTools 完全一致（非对象条目/无名声明跳过），宿主工具
// （googleSearch 家族 / urlContext / codeExecution）在每个条目上**至多计一次**
// ——顺序也保持 T1 的 switch 优先级。
func walkGeminiTools[S geminiReqSink](tools gjson.Result, cfg geminiToolConfig, sink S) error {
	var decls []gjson.Result
	if tools.IsArray() {
		for _, t := range tools.Array() {
			if !t.IsObject() {
				continue
			}
			switch {
			case t.Get("googleSearch").Exists():
				_ = sink.unsupported(geminiUnsupGoogleSearch)
			case t.Get("googleSearchRetrieval").Exists():
				_ = sink.unsupported(geminiUnsupGoogleSearchRetrieval)
			case t.Get("urlContext").Exists():
				_ = sink.unsupported(geminiUnsupURLContext)
			case t.Get("codeExecution").Exists():
				_ = sink.unsupported(geminiUnsupCodeExecution)
			}
			fds := t.Get("functionDeclarations")
			if !fds.IsArray() {
				continue
			}
			for _, d := range fds.Array() {
				if d.IsObject() && d.Get("name").Type == gjson.String {
					decls = append(decls, d)
				}
			}
		}
	}
	return sink.tools(decls, cfg)
}

// walkGeminiPart 单个 part → sink 回调。注解键（thought / thoughtSignature /
// mediaResolution / videoMetadata）先计数——它们与内容键并存时 part 仍合法，
// 而目标协议都没有对应载体（matrix D4）。
func walkGeminiPart[S geminiReqSink](p gjson.Result, sink S) error {
	if t := p.Get("thought"); t.Exists() && t.Type == gjson.True {
		_ = sink.unsupported(geminiUnsupPartsThought)
	}
	if s := p.Get("thoughtSignature"); s.Exists() && s.Type != gjson.Null {
		_ = sink.unsupported(geminiUnsupThoughtSignature)
	}
	if p.Get("mediaResolution").Exists() {
		_ = sink.unsupported(geminiUnsupMediaResolution)
	}
	if p.Get("videoMetadata").Exists() {
		_ = sink.unsupported(geminiUnsupVideoMetadata)
	}
	switch {
	case p.Get("text").Type == gjson.String:
		return sink.textPart(p.Get("text"))
	case p.Get("inlineData").IsObject():
		in := p.Get("inlineData")
		return sink.inlineData(in.Get("mimeType").Str, in.Get("data"))
	case p.Get("functionResponse").IsObject():
		fr := p.Get("functionResponse")
		return sink.functionResponse(fr.Get("name").Raw, fr.Get("response"))
	case p.Get("functionCall").IsObject():
		fc := p.Get("functionCall")
		return sink.functionCall(fc.Get("name").Raw, fc.Get("args"))
	case p.Get("fileData").IsObject():
		fd := p.Get("fileData")
		return sink.fileData(fd.Get("mimeType").Str, fd.Get("fileUri").Str)
	case p.Get("executableCode").IsObject():
		return sink.unsupported(geminiUnsupExecutableCode)
	case p.Get("codeExecutionResult").IsObject():
		return sink.unsupported(geminiUnsupCodeExecutionResult)
	}
	return nil
}

// geminiCallIDs functionCall ↔ functionResponse 的**唯一**配对状态（matrix D4
// 「name + 出现顺序回配」）：调用按出现序分配 `call_<n>` 入队（键 = 解码后的
// 函数名），响应按同名 FIFO 出队。chat 与 resp 两个发射器共用本状态（配对
// 语义只有一份），是否允许"孤儿响应自造 id"由发射器决定。
//
// 存成 FIFO 切片而不是 `map[string][]string`：发射器经接口/泛型实参传给遍历，
// 必然逃逸，map 的 hmap + 首个 bucket 是两次堆分配；切片只在首次调用时分配一次
// 背板（A17 分配面：BASE 的 map 版本在同一请求上多 1 次分配）。回配按名字从头
// 扫描 = 最早的未回配调用，语义与 per-name 队列一致。
type geminiCallIDs struct {
	seq   int          // 已分配 id 数（call_<n>，1-based）
	calls []geminiCall // 未回配调用（FIFO by name）
}

// geminiCall 一个待回配的调用。
type geminiCall struct {
	name string
	id   string
}

// next 分配一个新的 `call_<n>` 并登记（键 = 解码后的函数名）。
func (c *geminiCallIDs) next(name string) string {
	c.seq++
	id := "call_" + strconv.Itoa(c.seq)
	if c.calls == nil {
		c.calls = make([]geminiCall, 0, 4)
	}
	c.calls = append(c.calls, geminiCall{name: name, id: id})
	return id
}

// match 取最早一个未回配的同名 call id（就地移除，保持其余顺序）。
func (c *geminiCallIDs) match(name string) (string, bool) {
	for i := range c.calls {
		if c.calls[i].name != name {
			continue
		}
		id := c.calls[i].id
		c.calls = append(c.calls[:i], c.calls[i+1:]...)
		return id, true
	}
	return "", false
}
