// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// gemini_to_mess 请求面用例（spec gemini-to-mess §4.2 逐行表 / §8 A1、A2、A5、
// A10、A11、A12）。
//
// 断言口径（与 T2a 同形）：落点用 gjson 逐字段；字节 golden 只在最小体上给一条
// （锁顶层键序）；丢弃计数用**键集合**断言——键必须来自固定枚举，多一个也是红。

const geminiMessDir = domain.ProtocolConvertGeminiToMess

// convGeminiMessRequest 跑一次请求转换（失败即 Fatal）。
func convGeminiMessRequest(t *testing.T, in string) []byte {
	t.Helper()
	out, err := ConvertRequest([]byte(in), geminiMessDir)
	require.NoError(t, err)
	require.True(t, json.Valid(out), "产物必须是合法 JSON：%s", out)
	return out
}

// messReqDropFields 本方向请求面计数的字段名集合（已排序）。
func messReqDropFields(t *testing.T) []string {
	t.Helper()
	return reqDropFieldsOf(t, geminiMessDir)
}

// TestGeminiToMessRequestText 最小体：顶层键按字母序（max_tokens / messages /
// model / system），system 折叠成 **JSON 字符串**而不是块数组。
func TestGeminiToMessRequestText(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"model":"gemini-2.5-pro",
		"systemInstruction":{"parts":[{"text":"be brief"},{"text":"be kind"}]},
		"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	require.Equal(t,
		`{"max_tokens":4096,"messages":[{"content":[{"text":"hi","type":"text"}],"role":"user"}],`+
			`"model":"gemini-2.5-pro","system":"be brief\nbe kind"}`, string(out),
		"顶层键序 + system 折叠 + max_tokens 缺省")
	require.Empty(t, messReqDropFields(t))
	// system 是字符串（不是 [{"type":"text",…}]）：这是与官方"块数组也接受"的
	// 取舍点，钉死以免被"统一成块数组"的重构悄悄改掉。
	require.Equal(t, gjson.String, gjson.GetBytes(out, "system").Type)
}

// TestGeminiToMessRequestMessagesMerge 相邻同 role 合并：一轮内的多个 text part
// 与相邻同 role 的两轮都并进**同一个** messages[] 元素；角色一变就切断。
func TestGeminiToMessRequestMessagesMerge(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[
		{"role":"user","parts":[{"text":"a"},{"text":"b"}]},
		{"role":"user","parts":[{"text":"c"}]},
		{"role":"model","parts":[{"text":"d"}]},
		{"role":"model","parts":[{"text":"e"},{"text":"f"}]},
		{"role":"user","parts":[{"text":"g"}]}]}`)
	msgs := gjson.GetBytes(out, "messages").Array()
	require.Len(t, msgs, 3, "合并后 = user / assistant / user 三段")
	require.Equal(t, "user", gjson.GetBytes(out, "messages.0.role").String())
	require.Len(t, msgs[0].Get("content").Array(), 3, "相邻 user 轮的 text part 全部并入一个元素")
	require.Equal(t, "assistant", gjson.GetBytes(out, "messages.1.role").String())
	require.Len(t, msgs[1].Get("content").Array(), 3)
	require.Equal(t, []string{"a", "b", "c"}, []string{
		gjson.GetBytes(out, "messages.0.content.0.text").String(),
		gjson.GetBytes(out, "messages.0.content.1.text").String(),
		gjson.GetBytes(out, "messages.0.content.2.text").String(),
	}, "顺序即输入顺序")
	require.Empty(t, messReqDropFields(t))
}

// TestGeminiToMessRequestEmptyTurnDropped 全被丢弃的一轮**不产** messages[] 元素
// （`content:[]` 是上游会拒的形态）：唯一 part 是不可承载的 inlineData。
func TestGeminiToMessRequestEmptyTurnDropped(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[
		{"role":"user","parts":[{"inlineData":{"mimeType":"image/bmp","data":"QUJD"}}]},
		{"role":"model","parts":[{"text":"ok"}]}]}`)
	require.Len(t, gjson.GetBytes(out, "messages").Array(), 1, "空轮不产生元素（也不留空 content）")
	require.Equal(t, "assistant", gjson.GetBytes(out, "messages.0.role").String())
	require.Equal(t, []string{"inlineData"}, messReqDropFields(t))
}

// TestGeminiToMessRequestInlineData inlineData 三态：4 个图片 mime → image、
// pdf → document、其余 mime → 计数。
func TestGeminiToMessRequestInlineData(t *testing.T) {
	for _, mime := range []string{"image/jpeg", "image/png", "image/gif", "image/webp"} {
		ResetDropCounts()
		out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[
			{"inlineData":{"mimeType":"`+mime+`","data":"QUJD"}}]}]}`)
		require.Equal(t, "image", gjson.GetBytes(out, "messages.0.content.0.type").String(), mime)
		require.Equal(t, "base64", gjson.GetBytes(out, "messages.0.content.0.source.type").String(), mime)
		require.Equal(t, mime, gjson.GetBytes(out, "messages.0.content.0.source.media_type").String())
		require.Equal(t, "QUJD", gjson.GetBytes(out, "messages.0.content.0.source.data").String())
		require.Empty(t, messReqDropFields(t), "有载体的 mime 不得计数：%s", mime)
	}
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[
		{"inlineData":{"mimeType":"application/pdf","data":"QUJD"}}]}]}`)
	require.Equal(t, "document", gjson.GetBytes(out, "messages.0.content.0.type").String())
	require.Equal(t, "application/pdf", gjson.GetBytes(out, "messages.0.content.0.source.media_type").String())
	require.Empty(t, messReqDropFields(t))

	for _, mime := range []string{"image/bmp", "text/plain", "audio/wav"} {
		ResetDropCounts()
		convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[
			{"inlineData":{"mimeType":"`+mime+`","data":"QUJD"}},{"text":"x"}]}]}`)
		require.Equal(t, []string{"inlineData"}, messReqDropFields(t), "白名单外 mime：%s", mime)
	}
}

// TestGeminiToMessRequestFunctionRoundTrip 工具往返：model 轮 functionCall →
// tool_use{id:call_n,input 对象}，user 轮 functionResponse → tool_result
// （`tool_use_id` 指向配对调用、**不写** is_error/status）。
func TestGeminiToMessRequestFunctionRoundTrip(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[
		{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"SF"}}},
			{"functionCall":{"name":"get_time","args":{}}}]},
		{"role":"user","parts":[
			{"functionResponse":{"name":"get_time","response":{"now":"12:00"}}},
			{"functionResponse":{"name":"get_weather","response":{"temp":21}}}]}]}`)
	require.Equal(t, "tool_use", gjson.GetBytes(out, "messages.0.content.0.type").String())
	require.Equal(t, "call_1", gjson.GetBytes(out, "messages.0.content.0.id").String())
	require.Equal(t, "SF", gjson.GetBytes(out, "messages.0.content.0.input.city").String())
	require.Equal(t, "call_2", gjson.GetBytes(out, "messages.0.content.1.id").String())
	require.Equal(t, "tool_result", gjson.GetBytes(out, "messages.1.content.0.type").String())
	require.Equal(t, "call_2", gjson.GetBytes(out, "messages.1.content.0.tool_use_id").String(),
		"按 name + 出现序 FIFO 配对（不是按位置硬套）")
	require.Equal(t, "call_1", gjson.GetBytes(out, "messages.1.content.1.tool_use_id").String())
	// 响应体是任意 JSON ⇒ 紧凑文本作为 text 块的字符串值（Mess 没有结构化结果通道）。
	require.Equal(t, `{"now":"12:00"}`, gjson.GetBytes(out, "messages.1.content.0.content.0.text").String())
	require.Equal(t, "text", gjson.GetBytes(out, "messages.1.content.0.content.0.type").String())
	require.False(t, gjson.GetBytes(out, "messages.1.content.0.is_error").Exists(), "gemini 无该位，不发明")
	require.False(t, gjson.GetBytes(out, "messages.1.content.0.status").Exists())
	require.Empty(t, messReqDropFields(t))
}

// TestGeminiToMessRequestFunctionDrops 工具的四个丢弃分支，键**全部**是既有固定
// 枚举值（不新造键）：
//   - user 轮的 functionCall ⇒ functionCall；
//   - model 轮的 functionResponse ⇒ functionResponse；
//   - 孤儿 functionResponse（无同名调用）⇒ functionResponse + 不发块；
//   - 非对象 args ⇒ `input:{}` + tool_arguments_nonjson。
func TestGeminiToMessRequestFunctionDrops(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[
		{"role":"user","parts":[{"functionCall":{"name":"f","args":{}}},{"text":"x"}]},
		{"role":"model","parts":[{"functionResponse":{"name":"f","response":{}}},{"text":"y"}]}]}`)
	require.Len(t, gjson.GetBytes(out, "messages").Array(), 2)
	require.Len(t, gjson.GetBytes(out, "messages.0.content").Array(), 1, "被丢弃的 functionCall 不落块")
	require.Len(t, gjson.GetBytes(out, "messages.1.content").Array(), 1, "被丢弃的 functionResponse 不落块")
	require.Equal(t, []string{"functionCall", "functionResponse"}, messReqDropFields(t))

	// 孤儿响应：没有配对的 tool_use ⇒ 丢弃 + 计数（不自造 id、不伪造调用）。
	ResetDropCounts()
	out = convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[
		{"functionResponse":{"name":"nobody","response":{}}},{"text":"x"}]}]}`)
	require.Len(t, gjson.GetBytes(out, "messages.0.content").Array(), 1)
	require.Equal(t, []string{"functionResponse"}, messReqDropFields(t))

	// 非对象 args：tool_use.input 必须是对象 ⇒ {} + 计数。
	ResetDropCounts()
	out = convGeminiMessRequest(t, `{"contents":[{"role":"model","parts":[
		{"functionCall":{"name":"f","args":"not-an-object"}}]}]}`)
	require.Equal(t, "{}", gjson.GetBytes(out, "messages.0.content.0.input").Raw)
	require.Equal(t, []string{"tool_arguments_nonjson"}, messReqDropFields(t))
}

// TestGeminiToMessRequestGenerationConfig 上限归一化 + 采样参数全计数（GA 形态
// 没有 temperature/top_p/top_k）+ stopSequences **不截断**。
func TestGeminiToMessRequestGenerationConfig(t *testing.T) {
	// maxOutputTokens 缺失/非法 ⇒ maxTokensField 的缺省 4096（**不是** 0）。
	for _, in := range []string{`{}`, `{"maxOutputTokens":0}`, `{"maxOutputTokens":-5}`, `{"maxOutputTokens":2e9}`} {
		ResetDropCounts()
		out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
			"generationConfig":`+in+`}`)
		require.Equal(t, float64(defaultMaxTokens), gjson.GetBytes(out, "max_tokens").Float(), "输入：%s", in)
	}
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"maxOutputTokens":32000}}`)
	require.Equal(t, float64(32000), gjson.GetBytes(out, "max_tokens").Float())

	ResetDropCounts()
	out = convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"temperature":0.5,"topP":0.9,"topK":3,"candidateCount":2,"seed":7,
			"presencePenalty":0.1,"frequencyPenalty":0.2,"responseModalities":["TEXT"],
			"imageConfig":{"aspectRatio":"1:1"},"stopSequences":["a","b","c","d","e"]}}`)
	require.Equal(t, []string{
		"candidateCount", "frequencyPenalty", "imageConfig", "presencePenalty",
		"responseModalities", "seed", "temperature", "topK", "top_p",
	}, messReqDropFields(t), "采样参数各自计数（GA 形态无这四项）")
	require.Equal(t, 5, len(gjson.GetBytes(out, "stop_sequences").Array()),
		"stop_sequences 不截断（不复用 chat 的 maxChatStop=4 + stop_truncated）")
	require.False(t, gjson.GetBytes(out, "temperature").Exists(), "不写 GA 形态没有的字段")
	require.False(t, gjson.GetBytes(out, "top_p").Exists())
}

// TestGeminiToMessRequestThinking 思考钳制三态（A10）：
//   - 正常区间内 → 原值；
//   - 超上限 → 钳到 max_tokens-1；低于下限 → 钳到 1024；
//   - max_tokens ≤ 1024 → 无法承载 ⇒ 不发 + 计数 thinkingBudget。
func TestGeminiToMessRequestThinking(t *testing.T) {
	for _, tc := range []struct {
		gt   string // generationConfig 片段
		want string // 期望的 budget_tokens（"" = 不写 thinking）
	}{
		{`{"maxOutputTokens":8000,"thinkingConfig":{"thinkingBudget":4096}}`, "4096"},
		{`{"maxOutputTokens":8000,"thinkingConfig":{"thinkingBudget":64000}}`, "7999"}, // 钳上限
		{`{"maxOutputTokens":8000,"thinkingConfig":{"thinkingBudget":100}}`, "1024"},   // 钳下限
		{`{"maxOutputTokens":1024,"thinkingConfig":{"thinkingBudget":4096}}`, ""},      // 区间空
		{`{"thinkingConfig":{"thinkingBudget":4096}}`, "4095"},                         // 缺省 max_tokens=4096
		{`{"maxOutputTokens":8000,"thinkingConfig":{"thinkingBudget":0}}`, ""},         // 客户端关闭
	} {
		ResetDropCounts()
		out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
			"generationConfig":`+tc.gt+`}`)
		if tc.want == "" {
			require.False(t, gjson.GetBytes(out, "thinking").Exists(), "不得写 thinking：%s", tc.gt)
		} else {
			require.Equal(t, tc.want, gjson.GetBytes(out, "thinking.budget_tokens").Raw, "输入：%s", tc.gt)
			require.Equal(t, "enabled", gjson.GetBytes(out, "thinking.type").String())
		}
	}
	// 只有"无法承载"一态计数；关闭态（budget 0）不计数（没有信息丢失）。
	ResetDropCounts()
	convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"maxOutputTokens":1024,"thinkingConfig":{"thinkingBudget":4096}}}`)
	require.Equal(t, []string{"thinkingBudget"}, messReqDropFields(t))
	ResetDropCounts()
	convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"thinkingConfig":{"thinkingBudget":0}}}`)
	require.Empty(t, messReqDropFields(t))

	// includeThoughts 无独立载体（display 是另一维）。
	ResetDropCounts()
	convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":true}}}`)
	require.Equal(t, []string{"includeThoughts"}, messReqDropFields(t))
}

// TestGeminiToMessRequestStructuredOutput 结构化输出两态（A11）：
// 有 schema → output_config.format（清洗后、无 name/strict）；要 JSON 但无
// schema → 计数 responseSchema（新键）且**不写** output_config。
func TestGeminiToMessRequestStructuredOutput(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"responseMimeType":"application/json","responseSchema":{
			"type":"OBJECT","properties":{"a":{"type":"STRING","$ref":"#/x"}},"required":["a"]}}}`)
	require.Equal(t, "json_schema", gjson.GetBytes(out, "output_config.format.type").String())
	require.Equal(t, "object", gjson.GetBytes(out, "output_config.format.schema.type").String(), "type 小写化")
	require.Equal(t, "string", gjson.GetBytes(out, "output_config.format.schema.properties.a.type").String())
	require.False(t, gjson.GetBytes(out, "output_config.format.schema.properties.a.$ref").Exists(),
		"白名单外的键必须清洗掉")
	require.False(t, gjson.GetBytes(out, "output_config.format.name").Exists(), "GA 形态无 name")
	require.False(t, gjson.GetBytes(out, "output_config.format.strict").Exists(), "GA 形态无 strict")
	require.Equal(t, []string{"schema.$ref"}, messReqDropFields(t))

	// 要 JSON 但没有任何 schema 载体：mess 没有 json_object 等价物 ⇒ 计数 + 不写。
	ResetDropCounts()
	out = convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"responseMimeType":"application/json"}}`)
	require.False(t, gjson.GetBytes(out, "output_config").Exists())
	require.Equal(t, []string{"responseSchema"}, messReqDropFields(t), "新键 responseSchema")

	// 没要 JSON：既不写也不计数。
	ResetDropCounts()
	out = convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"generationConfig":{"responseMimeType":"text/plain"}}`)
	require.False(t, gjson.GetBytes(out, "output_config").Exists())
	require.Empty(t, messReqDropFields(t))
}

// TestGeminiToMessRequestTools tools 与 tool_choice 五态。
func TestGeminiToMessRequestTools(t *testing.T) {
	base := `{"contents":[{"role":"user","parts":[{"text":"x"}]}],"tools":[{"functionDeclarations":[
		{"name":"f","description":"d","parameters":{"type":"OBJECT","properties":{"a":{"type":"STRING"}}}},
		{"name":"g"}]}],"toolConfig":{"functionCallingConfig":{"mode":%s}}}`
	for _, tc := range []struct{ mode, want string }{
		{`"AUTO"`, `{"type":"auto"}`},
		{`"NONE"`, `{"type":"none"}`},
		{`"ANY"`, `{"type":"any"}`},
		{`"MODE_UNSPECIFIED"`, ""},
	} {
		ResetDropCounts()
		out := convGeminiMessRequest(t, fmt.Sprintf(base, tc.mode))
		require.Equal(t, "f", gjson.GetBytes(out, "tools.0.name").String())
		require.Equal(t, "d", gjson.GetBytes(out, "tools.0.description").String())
		require.Equal(t, "string", gjson.GetBytes(out, "tools.0.input_schema.properties.a.type").String(),
			"工具参数走同一清洗器（键有界）")
		require.False(t, gjson.GetBytes(out, "tools.0.type").Exists(), "不发 type:custom")
		// 零参工具（`{"name":"g"}`，没有 `parameters`）也必须发 `input_schema`：
		// 它是官方必填字段，缺键上游 400。空 schema 与同仓 chat→mess / resp→mess
		// 的产物逐字一致（`emptyObjectSchema` = `{"type":"object"}`）。
		require.JSONEq(t, `{"type":"object"}`, gjson.GetBytes(out, "tools.1.input_schema").Raw,
			"零参工具 ⇒ input_schema:{\"type\":\"object\"}（不是缺键）")
		if tc.want == "" {
			require.False(t, gjson.GetBytes(out, "tool_choice").Exists(), "mode %s", tc.mode)
		} else {
			require.Equal(t, tc.want, gjson.GetBytes(out, "tool_choice").Raw, "mode %s", tc.mode)
		}
		require.Empty(t, messReqDropFields(t), "mode %s", tc.mode)
	}

	// ANY + 单名单 ⇒ 收窄成具体工具。
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f"]}}}`)
	require.Equal(t, `{"name":"f","type":"tool"}`, gjson.GetBytes(out, "tool_choice").Raw)
	require.Empty(t, messReqDropFields(t))

	// ANY + 多名单 ⇒ any + 计数（Mess 只能表达"必须调某个工具"）。
	ResetDropCounts()
	out = convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"x"}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f","g"]}}}`)
	require.Equal(t, `{"type":"any"}`, gjson.GetBytes(out, "tool_choice").Raw)
	require.Equal(t, []string{"allowedFunctionNames"}, messReqDropFields(t))
}

// TestGeminiToMessRequestAllDropKeys A5/A12：本方向请求面的键集合**恰好**是这些
// 固定值（既有枚举里本方向用得到的 25 个 + 5 个新键 + 1 个复用字面）。
// 多一个键也红——计数键必须来自固定枚举（P7b）。
//
// 既有枚举 27 个里**不可触发**的两个：`stop_truncated`（本方向不截断）与
// `stopSequences`（本方向有载体）。这条差异本身就是"不共用 chat 停序列逻辑"的证据。
func TestGeminiToMessRequestAllDropKeys(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{
		"model":"gemini-2.5-pro",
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
				{"fileData":{"mimeType":"image/png","fileUri":"files/abc"}},
				{"inlineData":{"mimeType":"image/bmp","data":"QUJD"}},
				{"functionCall":{"name":"inuser","args":{}}},
				{"functionResponse":{"name":"orphan","response":{}}}]},
			{"role":"model","parts":[
				{"text":"a"},
				{"functionResponse":{"name":"inmodel","response":{}}},
				{"functionCall":{"name":"f","args":"scalar"}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}}}]}],
		"generationConfig":{
			"maxOutputTokens":1024,
			"topK":3,"temperature":0.25,"topP":0.5,"candidateCount":2,
			"seed":7,"presencePenalty":0.1,"frequencyPenalty":0.2,
			"responseModalities":["TEXT"],"imageConfig":{"aspectRatio":"1:1"},
			"thinkingConfig":{"thinkingBudget":4096,"includeThoughts":true},
			"responseMimeType":"application/json",
			"responseSchema":{"type":"object","zz_unknown":1},
			"responseJsonSchema":{"type":"object"}},
		"tools":[
			{"googleSearch":{}},
			{"googleSearchRetrieval":{}},
			{"urlContext":{}},
			{"codeExecution":{}}],
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["f","g"]}}}`)
	require.Equal(t, []string{
		"allowedFunctionNames", "cachedContent", "candidateCount", "codeExecution",
		"codeExecutionResult", "executableCode", "fileData", "frequencyPenalty",
		"functionCall", "functionResponse", "googleSearch", "googleSearchRetrieval",
		"imageConfig", "includeThoughts", "inlineData", "mediaResolution",
		"parts_thought", "presencePenalty", "responseJsonSchema", "responseModalities",
		"safetySettings", "schema.other", "seed", "temperature", "thinkingBudget",
		"thoughtSignature", "tool_arguments_nonjson", "topK", "top_p", "urlContext",
		"videoMetadata",
	}, messReqDropFields(t), "键集合必须**恰好**是固定枚举里的这些值（多/少都红）")
	for _, k := range messReqDropFields(t) {
		require.NotContains(t, k, "|", "键不得带方向前缀拼接：%q", k)
	}
	// 触发物必须真的落地/不落地（不是只看计数）。
	require.Equal(t, "sys", gjson.GetBytes(out, "system").String())
	require.Equal(t, "historic thought", gjson.GetBytes(out, "messages.0.content.1.text").String(),
		"thought part 计数但内容照发（三方向同口径）")
	require.Equal(t, "tool_use", gjson.GetBytes(out, "messages.1.content.1.type").String())
	require.Equal(t, "{}", gjson.GetBytes(out, "messages.1.content.1.input").Raw, "非对象 args ⇒ {}")
	require.Equal(t, "call_1", gjson.GetBytes(out, "messages.2.content.0.tool_use_id").String(),
		"孤儿响应不发块，故第 3 段的唯一 tool_result 用到 call_1")
	require.Len(t, gjson.GetBytes(out, "messages.2.content").Array(), 1)
	// responseSchema 优先、另一份载体计数（共用 geminiSchemaCarrier 的同一份实现）。
	require.Equal(t, "json_schema", gjson.GetBytes(out, "output_config.format.type").String())
}

// TestGeminiToMessRequestKeptKeysNotDropped 有载体的构造**不得**计数：图片/pdf
// inlineData、stopSequences（不截断）、thinking（区间合法）、output_config。
func TestGeminiToMessRequestKeptKeysNotDropped(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[
		{"inlineData":{"mimeType":"image/png","data":"QUJD"}},
		{"inlineData":{"mimeType":"application/pdf","data":"QUJD"}}]}],
		"generationConfig":{"maxOutputTokens":8000,"stopSequences":["a","b","c","d","e"],
			"thinkingConfig":{"thinkingBudget":2048},"responseMimeType":"application/json",
			"responseSchema":{"type":"object"}}}`)
	require.Equal(t, "image", gjson.GetBytes(out, "messages.0.content.0.type").String())
	require.Equal(t, "document", gjson.GetBytes(out, "messages.0.content.1.type").String())
	require.True(t, gjson.GetBytes(out, "thinking").Exists())
	require.True(t, gjson.GetBytes(out, "output_config").Exists())
	require.Empty(t, messReqDropFields(t), "四个有载体的构造都不得计数")
}

// TestGeminiToMessRequestSchemaDropKeysBounded A12：1000 个互异未知 schema 关键字
// ⇒ 只有固定键 `schema.other`（键集合大小不随客户端字节增长）。
func TestGeminiToMessRequestSchemaDropKeysBounded(t *testing.T) {
	var props strings.Builder
	for i := 0; i < 1000; i++ {
		if i > 0 {
			props.WriteByte(',')
		}
		fmt.Fprintf(&props, `"k%d":{"type":"STRING","zz_%d":"x"}`, i, i)
	}
	ResetDropCounts()
	out := convGeminiMessRequest(t, `{"contents":[{"role":"user","parts":[{"text":"q"}]}],
		"generationConfig":{"responseMimeType":"application/json","responseSchema":{
			"type":"OBJECT","properties":{`+props.String()+`}}}}`)
	require.Equal(t, []string{"schema.other"}, messReqDropFields(t))
	require.Equal(t, int64(1000), DropCounts()[string(geminiMessDir)+"|req|schema.other"])
	require.Equal(t, 1000, len(gjson.GetBytes(out, "output_config.format.schema.properties").Map()))
}

// TestGeminiToMessRequestEmptyMessagesRejected 整轮被丢光 ⇒ 本地 400。
//
// `contents` 非空但唯一 part 是不可承载的 `fileData`（gemini 无该载体）：messages
// 会是空数组，而 Anthropic 的 `messages` 是 `minItems: 1` ⇒ 上游 400 且错误信息
// 不含"哪个字段被丢"。本地判死走同一个 `errGeminiRequest`（400 INVALID_ARGUMENT），
// 与"非法请求体"共用信封——这比"发空数组换回一个上游 400"更可诊断。
func TestGeminiToMessRequestEmptyMessagesRejected(t *testing.T) {
	for _, in := range []string{
		`{"contents":[{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":"files/x"}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"executableCode":{"language":"PYTHON","code":"1"}}]}]}`,
		`{"contents":[{"role":"model","parts":[{"codeExecutionResult":{"outcome":"OUTCOME_OK"}}]}]}`,
	} {
		ResetDropCounts()
		out, err := ConvertRequest([]byte(in), geminiMessDir)
		require.ErrorIs(t, err, errGeminiRequest, "输入：%s", in)
		require.Nil(t, out, "不得产出 `messages: []` 的请求体")
		require.NotEmpty(t, messReqDropFields(t), "整轮被丢必须留计数（可观测）")
	}
	// 只要还有一轮可承载，就照常产请求体（判死条件只是"空"）。
	out := convGeminiMessRequest(t, `{"contents":[
		{"role":"user","parts":[{"fileData":{"mimeType":"image/png","fileUri":"files/x"}}]},
		{"role":"model","parts":[{"text":"ok"}]}]}`)
	require.Equal(t, "assistant", gjson.GetBytes(out, "messages.0.role").String())
}

// TestGeminiToMessRequestInvalid 客户端形态非法 ⇒ errGeminiRequest（proxy 侧
// 400 INVALID_ARGUMENT），且**不**返回产物。
func TestGeminiToMessRequestInvalid(t *testing.T) {
	for _, in := range []string{
		`{}`,
		`{"contents":[]}`,
		`{"contents":[{"role":"ai","parts":[{"text":"x"}]}]}`,
		`{"contents":[{"parts":[]}]}`,
		`{"contents":[{"parts":[{}]}]}`,
		`{"systemInstruction":{"parts":[]},"contents":[{"parts":[{"text":"x"}]}]}`,
		`not-json`,
	} {
		out, err := ConvertRequest([]byte(in), geminiMessDir)
		require.ErrorIs(t, err, errGeminiRequest, "输入：%s", in)
		require.Nil(t, out)
	}
}

// TestGeminiToMessZeroArgToolParity A5 的跨方向一致性：**零参工具**在三个以 mess
// 为目标的请求面上必须产出同一份 `input_schema`（`{"type":"object"}`）。
//
// 为什么值得单独钉：`input_schema` 是官方必填字段，缺键会被 Anthropic 400；
// 本方向初版按"缺 parameters 就整键不发"实现（理由是"与既有 mess 方向同口径"），
// 而既有两方向其实都发 `emptyObjectSchema`（`toolschema.go:820`，注释「无参工具
// 最常见」）——这条用例是那次 P6 评审的回归靶，三个方向一起比才挡得住"各自演化"。
func TestGeminiToMessZeroArgToolParity(t *testing.T) {
	got := map[domain.ProtocolConvert]string{
		domain.ProtocolConvertChatToMess: ConvertRequestOrFatal(t,
			`{"model":"m","messages":[{"role":"user","content":"hi"}],
			"tools":[{"type":"function","function":{"name":"now"}}]}`,
			domain.ProtocolConvertChatToMess),
		domain.ProtocolConvertRespToMess: ConvertRequestOrFatal(t,
			`{"model":"m","input":"hi","tools":[{"type":"function","name":"now"}]}`,
			domain.ProtocolConvertRespToMess),
		domain.ProtocolConvertGeminiToMess: string(convGeminiMessRequest(t,
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],
			"tools":[{"functionDeclarations":[{"name":"now"}]}]}`)),
	}
	for dir, out := range got {
		require.JSONEq(t, `{"type":"object"}`, gjson.Get(out, "tools.0.input_schema").Raw,
			"%s：零参工具必须发 input_schema{\"type\":\"object\"}", dir)
		require.Equal(t, "now", gjson.Get(out, "tools.0.name").String(), "%s", dir)
	}
}

// ConvertRequestOrFatal 跑一次请求转换并返回产物字符串（跨方向对比用）。
func ConvertRequestOrFatal(t *testing.T, in string, dir domain.ProtocolConvert) string {
	t.Helper()
	out, err := ConvertRequest([]byte(in), dir)
	require.NoError(t, err, "%s 输入：%s", dir, in)
	return string(out)
}
