// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// gemini_to_resp 请求面用例（spec gemini-to-resp §4.3 / §8 A5、A6、A12）。
//
// 断言口径：
//   - 落点用 gjson 逐字段（字节级 golden 只在最小体上给一条，锁住顶层键序）；
//   - 丢弃计数用**键集合**（方向|req|字段）：A5 要求 22 个键每个至少一条断言，
//     故 TestGeminiToRespRequestAllDropKeys 一次性覆盖全集并断言**集合相等**
//     （多计一个键也是红——键无界是 P7b 的 Critical）。

const geminiRespDir = domain.ProtocolConvertGeminiToResp

// convGeminiRespRequest 跑一次请求转换（失败即 Fatal）。
func convGeminiRespRequest(t *testing.T, in string) []byte {
	t.Helper()
	out, err := ConvertRequest([]byte(in), geminiRespDir)
	require.NoError(t, err)
	require.True(t, json.Valid(out), "产物必须是合法 JSON：%s", out)
	return out
}

// reqDropFields 本次请求面计数的字段名集合（已排序）。
func reqDropFields(t *testing.T) []string {
	t.Helper()
	prefix := string(geminiRespDir) + "|req|"
	var fields []string
	for k := range DropCounts() {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		fields = append(fields, strings.TrimPrefix(k, prefix))
	}
	sort.Strings(fields)
	return fields
}

// TestGeminiToRespRequestText 最小体：system → instructions、user 文本 → message
// item、model 回显；顶层键按字母序（input / instructions / model）。
func TestGeminiToRespRequestText(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, geminiContractFixtures()["req_text"])
	require.Equal(t,
		`{"input":[{"content":[{"text":"hi","type":"input_text"}],"role":"user","type":"message"}],`+
			`"instructions":"sys","model":"gemini-2.5-pro"}`,
		string(out), "字节级 golden：input/instructions/model 字母序 + item 形状")
	require.Empty(t, reqDropFields(t), "最小体不该有任何丢弃")
}

// TestGeminiToRespRequestSystemFold 多段 systemInstruction 按 "\n" 折叠成一条
// instructions（与 chat 目标同一实现 appendSystemFold）。
func TestGeminiToRespRequestSystemFold(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{
		"systemInstruction":{"parts":[{"text":"a"},{"text":"b"}]},
		"contents":[{"parts":[{"text":"q"}],"role":"user"}]}`)
	require.Equal(t, "a\nb", gjson.GetBytes(out, "instructions").String())
	require.Equal(t, "q", gjson.GetBytes(out, "input.0.content.0.text").String())
	require.Equal(t, []string{"input", "instructions"}, reqFields(t, out), "只允许 input/instructions 两个键")
}

// reqFields 产物顶层键（排序后）：锁"不多写客户端没给的东西"。
func reqFields(t *testing.T, out []byte) []string {
	t.Helper()
	var keys []string
	gjson.ParseBytes(out).ForEach(func(k, _ gjson.Result) bool {
		keys = append(keys, k.String())
		return true
	})
	sort.Strings(keys)
	return keys
}

// TestGeminiToRespRequestPartsAndFiles 图片/文件/相邻同 role 合并：
// inlineData 图片 → input_image、非图 inlineData → input_file.file_data、
// fileData(http) → input_file.file_url、fileData(非 http) ⇒ 计数丢弃。
func TestGeminiToRespRequestPartsAndFiles(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[
		{"role":"user","parts":[
			{"text":"q"},
			{"inlineData":{"mimeType":"image/png","data":"QUJD"}},
			{"inlineData":{"mimeType":"application/pdf","data":"REVG"}}]},
		{"role":"model","parts":[{"text":"a"}]},
		{"role":"user","parts":[
			{"fileData":{"mimeType":"application/pdf","fileUri":"https://x/y.pdf"}},
			{"fileData":{"mimeType":"application/pdf","fileUri":"files/abc"}}]}]}`)

	require.Equal(t, "message", gjson.GetBytes(out, "input.0.type").String())
	require.Equal(t, "user", gjson.GetBytes(out, "input.0.role").String())
	require.Equal(t, "input_text", gjson.GetBytes(out, "input.0.content.0.type").String())
	require.Equal(t, "input_image", gjson.GetBytes(out, "input.0.content.1.type").String())
	require.Equal(t, "data:image/png;base64,QUJD", gjson.GetBytes(out, "input.0.content.1.image_url").String())
	require.Equal(t, "input_file", gjson.GetBytes(out, "input.0.content.2.type").String())
	require.Equal(t, "data:application/pdf;base64,REVG", gjson.GetBytes(out, "input.0.content.2.file_data").String())

	require.Equal(t, "assistant", gjson.GetBytes(out, "input.1.role").String())
	require.Equal(t, "output_text", gjson.GetBytes(out, "input.1.content.0.type").String())
	require.Equal(t, "a", gjson.GetBytes(out, "input.1.content.0.text").String())
	require.True(t, gjson.GetBytes(out, "input.1.content.0.annotations").IsArray(), "assistant 文本要带 annotations:[]")

	require.Equal(t, "input_file", gjson.GetBytes(out, "input.2.content.0.type").String())
	require.Equal(t, "https://x/y.pdf", gjson.GetBytes(out, "input.2.content.0.file_url").String())
	require.False(t, gjson.GetBytes(out, "input.2.content.1").Exists(), "非 http 的 fileData 不得落地")
	require.Equal(t, []string{"fileData"}, reqDropFields(t), "只有非 http 的 fileData 计数")
}

// TestGeminiToRespRequestFunctionRoundTrip 工具调用与结果：两个独立 item、
// call_id 严格一致、不写 function_call 的 id（resp 的 id 必须是 fc_ 前缀）。
func TestGeminiToRespRequestFunctionRoundTrip(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[
		{"role":"user","parts":[{"text":"check"}]},
		{"role":"model","parts":[
			{"text":"calling"},
			{"functionCall":{"name":"get_weather","args":{"city":"SF","n":1}}}]},
		{"role":"user","parts":[
			{"functionResponse":{"name":"get_weather","response":{"temp":21}}}]}]}`)

	require.Equal(t, "message", gjson.GetBytes(out, "input.1.type").String())
	require.Equal(t, "function_call", gjson.GetBytes(out, "input.2.type").String())
	require.Equal(t, "call_1", gjson.GetBytes(out, "input.2.call_id").String())
	require.Equal(t, "get_weather", gjson.GetBytes(out, "input.2.name").String())
	require.Equal(t, `{"city":"SF","n":1}`, gjson.GetBytes(out, "input.2.arguments").String(),
		"arguments 是紧凑 JSON **字符串**（Gemini 的 args 对象反向序列化）")
	require.False(t, gjson.GetBytes(out, "input.2.id").Exists(), "禁写 function_call.id（会被上游 400）")

	require.Equal(t, "function_call_output", gjson.GetBytes(out, "input.3.type").String())
	require.Equal(t, "call_1", gjson.GetBytes(out, "input.3.call_id").String(), "配对必须严格一致")
	require.Equal(t, `{"temp":21}`, gjson.GetBytes(out, "input.3.output").String())
	require.Empty(t, reqDropFields(t), "配对成功的往返不该有丢弃")
}

// TestGeminiToRespRequestOrphanFunctionResponse A6：孤儿 functionResponse ⇒
// 不发 item、计数、请求体无 function_call_output（不自造 call id）。
func TestGeminiToRespRequestOrphanFunctionResponse(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"user","parts":[{"functionResponse":{"name":"never_called","response":{"x":1}}}]}]}`)
	require.False(t, strings.Contains(string(out), "function_call_output"),
		"孤儿响应不得写 function_call_output：%s", out)
	require.False(t, strings.Contains(string(out), "never_called"))
	require.Equal(t, []string{"functionResponse"}, reqDropFields(t), "孤儿响应必须计数")
}

// TestGeminiToRespRequestNonStandardPositions 官方非规范位：user 轮的
// functionCall、model 轮的 functionResponse 都计数丢弃（与 T1 同口径）。
func TestGeminiToRespRequestNonStandardPositions(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[
		{"role":"user","parts":[{"text":"q"},{"functionCall":{"name":"f","args":{}}}]},
		{"role":"model","parts":[{"text":"a"},{"functionResponse":{"name":"f","response":{"r":1}}}]}]}`)
	require.False(t, strings.Contains(string(out), "function_call\""), "user 轮的 functionCall 不得落地")
	require.Equal(t, []string{"functionCall", "functionResponse"}, reqDropFields(t))
	require.Equal(t, "q", gjson.GetBytes(out, "input.0.content.0.text").String(), "同轮文本仍要保留")
}

// TestGeminiToRespRequestReasoning 思考：thinkingBudget → reasoning.effort +
// summary:"auto"；开启时 temperature/top_p 不写并计数（与 reasoning 互斥）。
func TestGeminiToRespRequestReasoning(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"generationConfig":{"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true},
			"temperature":0.5,"topP":0.9}}`)
	require.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").String(), "2048 → medium（四档）")
	require.Equal(t, "auto", gjson.GetBytes(out, "reasoning.summary").String(), "summary 必须带（chat_resp.go:120-126）")
	require.False(t, gjson.GetBytes(out, "temperature").Exists(), "思考开启时不写 temperature")
	require.False(t, gjson.GetBytes(out, "top_p").Exists(), "思考开启时不写 top_p")
	require.Equal(t, []string{"includeThoughts", "temperature", "top_p"}, reqDropFields(t))

	// 未开思考：采样参数原样落地。
	ResetDropCounts()
	out = convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"generationConfig":{"temperature":0.25,"topP":1}}`)
	require.Equal(t, 0.25, gjson.GetBytes(out, "temperature").Float())
	require.Equal(t, float64(1), gjson.GetBytes(out, "top_p").Float())
	require.False(t, gjson.GetBytes(out, "reasoning").Exists())
	require.Empty(t, reqDropFields(t))
}

// TestGeminiToRespRequestStructuredOutput 结构化输出两态：有 schema →
// text.format json_schema（清洗后）；无 schema → json_object。
func TestGeminiToRespRequestStructuredOutput(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"generationConfig":{"responseMimeType":"application/json","responseSchema":{
			"type":"OBJECT","properties":{"a":{"type":"STRING","$ref":"#/x"}},"required":["a"]}}}`)
	require.Equal(t, "json_schema", gjson.GetBytes(out, "text.format.type").String())
	require.Equal(t, "response", gjson.GetBytes(out, "text.format.name").String())
	require.False(t, gjson.GetBytes(out, "text.format.strict").Bool(), "Gemini 的 schema 不是严格模式")
	require.Equal(t, "object", gjson.GetBytes(out, "text.format.schema.type").String(), "type 小写化")
	require.Equal(t, "string", gjson.GetBytes(out, "text.format.schema.properties.a.type").String())
	require.False(t, gjson.GetBytes(out, "text.format.schema.properties.a.$ref").Exists(), "白名单外的键必须清洗掉")
	require.Equal(t, []string{"schema.$ref"}, reqDropFields(t))

	ResetDropCounts()
	out = convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"generationConfig":{"responseMimeType":"application/json"}}`)
	require.Equal(t, "json_object", gjson.GetBytes(out, "text.format.type").String())
	require.Empty(t, reqDropFields(t))
}

// TestGeminiToRespRequestTools 工具声明与工具选择四态。
func TestGeminiToRespRequestTools(t *testing.T) {
	base := `{"contents":[{"parts":[{"text":"q"}]}],"tools":[{"functionDeclarations":[
		{"name":"f","description":"d","parameters":{"type":"OBJECT","properties":{"a":{"type":"STRING"}}}}]}],
		"toolConfig":{"functionCallingConfig":{"mode":%s}}}`
	for _, tc := range []struct{ mode, want string }{
		{`"AUTO"`, `"auto"`},
		{`"NONE"`, `"none"`},
		{`"ANY"`, `"required"`},
	} {
		ResetDropCounts()
		out := convGeminiRespRequest(t, fmt.Sprintf(base, tc.mode))
		require.Equal(t, "function", gjson.GetBytes(out, "tools.0.type").String())
		require.Equal(t, "f", gjson.GetBytes(out, "tools.0.name").String())
		require.Equal(t, "d", gjson.GetBytes(out, "tools.0.description").String())
		require.Equal(t, "string", gjson.GetBytes(out, "tools.0.parameters.properties.a.type").String(),
			"工具参数走同一清洗器（键有界）")
		require.Equal(t, tc.want, gjson.GetBytes(out, "tool_choice").Raw, "mode %s", tc.mode)
		require.Empty(t, reqDropFields(t), "mode %s", tc.mode)
	}

	// ANY + 单名单：收窄成具体函数（resp 能表达）。
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f"]}}}`)
	require.Equal(t, "function", gjson.GetBytes(out, "tool_choice.type").String())
	require.Equal(t, "f", gjson.GetBytes(out, "tool_choice.name").String())
	require.Empty(t, reqDropFields(t))

	// ANY + 多名单：名单表达不了 ⇒ required + 计数（固定键 allowedFunctionNames）。
	ResetDropCounts()
	out = convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f","g"]}}}`)
	require.Equal(t, `"required"`, gjson.GetBytes(out, "tool_choice").Raw)
	require.Equal(t, []string{"allowedFunctionNames"}, reqDropFields(t))

	// ANY + **空数组**：没有可丢失的信息（语义等价 required）⇒ 不计数
	// （spec §4.3 是「ANY + 多名单才计」；P7 评审 #2）。
	ResetDropCounts()
	out = convGeminiRespRequest(t, `{"contents":[{"parts":[{"text":"q"}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":[]}}}`)
	require.Equal(t, `"required"`, gjson.GetBytes(out, "tool_choice").Raw)
	require.Empty(t, reqDropFields(t), "空名单不计 allowedFunctionNames")
}

// TestGeminiToRespRequestAllDropKeys A5：22 个请求面丢弃键**每个至少一条断言**
// ——本用例一次触发全部可触发键，并断言**键集合相等**（多一个键也红：计数键
// 必须来自固定枚举）。
func TestGeminiToRespRequestAllDropKeys(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{
		"cachedContent":"cc",
		"safetySettings":[{"category":"x","threshold":"y"}],
		"systemInstruction":{"parts":[{"text":"sys"}]},
		"contents":[
			{"role":"user","parts":[
				{"text":"q"},
				{"thought":true,"text":"historic thought"},
				{"text":"annotated","thoughtSignature":"sig","mediaResolution":"MEDIA_RESOLUTION_HIGH",
					"videoMetadata":{"fps":1}},
				{"executableCode":{"language":"PYTHON","code":"1"}},
				{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"1"}},
				{"fileData":{"mimeType":"image/png","fileUri":"files/abc"}}]},
			{"role":"model","parts":[
				{"text":"a"},
				{"functionCall":{"name":"f","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}}}]}],
		"generationConfig":{
			"topK":3,"candidateCount":2,"stopSequences":["a","b"],
			"responseModalities":["TEXT"],"imageConfig":{"aspectRatio":"1:1"},
			"thinkingConfig":{"thinkingBudget":0,"includeThoughts":true},
			"responseMimeType":"application/json",
			"responseSchema":{"type":"object"},
			"responseJsonSchema":{"type":"object"}},
		"tools":[
			{"googleSearch":{}},
			{"googleSearchRetrieval":{}},
			{"urlContext":{}},
			{"codeExecution":{}}]}`)
	require.Equal(t, []string{
		"cachedContent", "candidateCount", "codeExecution", "codeExecutionResult",
		"executableCode", "fileData", "googleSearch", "googleSearchRetrieval",
		"imageConfig", "includeThoughts", "mediaResolution", "parts_thought",
		"responseJsonSchema", "responseModalities", "safetySettings", "stopSequences",
		"thoughtSignature", "topK", "urlContext", "videoMetadata",
	}, reqDropFields(t), "键集合必须**恰好**是固定枚举里的这些值（多/少都红）")
	// 计数键不得含客户端字节（P7b）：所有键都在枚举里，故产物里也不该出现 schema
	// 之外的拼接痕迹。
	for _, k := range reqDropFields(t) {
		require.NotContains(t, k, ".", "schema 家族以外的键不该带前缀：%q", k)
	}
	// 触发物必须真的落地/不落地（不是"只看计数"）。
	require.Equal(t, "sys", gjson.GetBytes(out, "instructions").String())
	require.Equal(t, "historic thought", gjson.GetBytes(out, "input.0.content.1.text").String(),
		"thought part 计数但内容照发（与 T1 同口径）")
	require.Equal(t, "annotated", gjson.GetBytes(out, "input.0.content.2.text").String(),
		"注解键与内容键并存时内容照发（注解各自计数）")
	require.Equal(t, "call_1", gjson.GetBytes(out, "input.2.call_id").String())
	require.Equal(t, "call_1", gjson.GetBytes(out, "input.3.call_id").String())
}

// TestGeminiToRespRequestKeptKeysNotDropped A5 的另一半：有载体的构造**不得**
// 计数（inlineData 与 stop_truncated 是本方向唯一两个"能落地"的 T1 键）。
func TestGeminiToRespRequestKeptKeysNotDropped(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespRequest(t, `{"contents":[{"role":"user","parts":[
		{"inlineData":{"mimeType":"image/png","data":"QUJD"}}]}],
		"generationConfig":{"stopSequences":["a","b","c","d","e"]}}`)
	require.Equal(t, "input_image", gjson.GetBytes(out, "input.0.content.0.type").String())
	require.Equal(t, []string{"stopSequences"}, reqDropFields(t),
		"inlineData 有载体（不计数）；stopSequences 在 resp 无载体（整条计数，不做 chat 的 4 条截断）")
}

// TestGeminiToRespRequestSchemaDropKeysBounded A12：1000 个互异未知 schema
// 关键字 ⇒ 只有固定键（`schema.other`），键集合大小不随客户端字节增长。
func TestGeminiToRespRequestSchemaDropKeysBounded(t *testing.T) {
	var props strings.Builder
	for i := 0; i < 1000; i++ {
		if i > 0 {
			props.WriteByte(',')
		}
		fmt.Fprintf(&props, `"k%d":{"type":"STRING","zz_%d":"x"}`, i, i)
	}
	in := `{"contents":[{"parts":[{"text":"q"}]}],"generationConfig":{"responseMimeType":"application/json",
		"responseSchema":{"type":"OBJECT","properties":{` + props.String() + `}}}}`
	ResetDropCounts()
	out := convGeminiRespRequest(t, in)
	require.Equal(t, []string{"schema.other"}, reqDropFields(t),
		"1000 个互异未知键必须折进同一个固定键（否则包级计数表无界）")
	require.Equal(t, int64(1000), DropCounts()[string(geminiRespDir)+"|req|schema.other"])
	require.Equal(t, 1000, len(gjson.GetBytes(out, "text.format.schema.properties").Map()))
}

// TestGeminiToRespRequestInvalid 客户端形态非法 ⇒ errGeminiRequest（proxy 侧
// 400 INVALID_ARGUMENT），且**不**返回产物。
func TestGeminiToRespRequestInvalid(t *testing.T) {
	for _, in := range []string{
		`{}`,
		`{"contents":[]}`,
		`{"contents":[{"role":"ai","parts":[{"text":"x"}]}]}`,
		`{"contents":[{"parts":[]}]}`,
		`{"contents":[{"parts":[{}]}]}`,
		`{"systemInstruction":{"parts":[]},"contents":[{"parts":[{"text":"x"}]}]}`,
		`not-json`,
	} {
		out, err := ConvertRequest([]byte(in), geminiRespDir)
		require.ErrorIs(t, err, errGeminiRequest, "输入：%s", in)
		require.Nil(t, out)
	}
}

// reqDropFieldsOf 指定方向的请求面丢弃字段集合（reqDropFields 的前缀变体：
// 本用例要跨两个方向比对同一份共享实现）。
func reqDropFieldsOf(t *testing.T, dir domain.ProtocolConvert) []string {
	t.Helper()
	prefix := string(dir) + "|req|"
	var fields []string
	for k := range DropCounts() {
		if strings.HasPrefix(k, prefix) {
			fields = append(fields, strings.TrimPrefix(k, prefix))
		}
	}
	sort.Strings(fields)
	return fields
}

// TestGeminiSchemaCarrierPriority 两个目标共用 geminiSchemaCarrier 的**鉴别性**
// 断言（P6 抽单点后的覆盖补齐）：两份载体同时出现时 `responseSchema` 优先——
// 输出里的 schema 必须是 primary 的那份，且**只**计一次 `responseJsonSchema`。
// 两份 schema 刻意写成**可区分**的形状：此前两份实现各自被测过，但没有任何用例
// 让两份载体的内容不同（都写 `{"type":"OBJECT"}` 时"优先级写反"照样绿）。
func TestGeminiSchemaCarrierPriority(t *testing.T) {
	primary := `{"type":"OBJECT","properties":{"fromPrimary":{"type":"STRING"}}}`
	alt := `{"type":"OBJECT","properties":{"fromAlt":{"type":"NUMBER"}}}`
	for _, tc := range []struct {
		dir    domain.ProtocolConvert
		schema string // 输出里 schema 的 gjson 路径
	}{
		{domain.ProtocolConvertGeminiToResp, "text.format.schema"},
		{domain.ProtocolConvertGeminiToChat, "response_format.json_schema.schema"},
	} {
		ResetDropCounts()
		body := `{"contents":[{"role":"user","parts":[{"text":"q"}]}],
			"generationConfig":{"responseMimeType":"application/json",
				"responseSchema":` + primary + `,"responseJsonSchema":` + alt + `}}`
		out, err := ConvertRequest([]byte(body), tc.dir)
		require.NoError(t, err)
		require.Equal(t, "fromPrimary",
			gjson.GetBytes(out, tc.schema+".properties.@keys.0").String(),
			"%s：responseSchema 优先", tc.dir)
		require.False(t, gjson.GetBytes(out, tc.schema+".properties").Get("fromAlt").Exists(),
			"%s：alt 载体不得抢占", tc.dir)
		require.Equal(t, []string{"responseJsonSchema"}, reqDropFieldsOf(t, tc.dir),
			"%s：另一份载体恰好计一次", tc.dir)
	}
}
