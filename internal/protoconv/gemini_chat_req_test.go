// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// geminiContractFixtures gemini_to_chat 的**契约输入体**（两面各一份）：capability
// (c3) 的 `capabilityRequestBodies` 与本文件/响应文件的 golden 用例共用同一份，
// 改一处两边一起动（夹具不许两处各抄一遍）。
//
// 键名与 capability 的 `reqSrc`/`respSrc` 一一对应。
func geminiContractFixtures() map[string]string {
	return map[string]string{
		// 请求面最小合法体：system + 一轮 user 文本 + 一轮 model 文本。
		"req_text": `{"contents":[{"parts":[{"text":"hi"}],"role":"user"}],"model":"gemini-2.5-pro","systemInstruction":{"parts":[{"text":"sys"}]}}`,
		// 响应面最小合法体：chat 上游的典型非流式响应（usage 带缓存命中）。
		"resp_chat": `{"choices":[{"finish_reason":"stop","index":0,"message":{"role":"assistant","content":"hello"}}],"created":1,"id":"chatcmpl-1","model":"gpt-4o","object":"chat.completion","usage":{"completion_tokens":4,"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":6},"total_tokens":14}}`,
	}
}

// TestGeminiToChatRequestText 文本往返的**字节级 golden**（请求侧字节级 + 输出键
// 字母序，spec §4.5）。
func TestGeminiToChatRequestText(t *testing.T) {
	in := geminiContractFixtures()["req_text"]
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.Equal(t,
		`{"messages":[{"content":"sys","role":"system"},{"content":"hi","role":"user"}],"model":"gemini-2.5-pro"}`,
		string(out), "请求侧字节级 golden：system 折叠在前、键序字母序")
}

// TestGeminiToChatRequestMultiTurnRoles contents 的 role=model → assistant，
// role 缺省 → user（官方：缺省即 user）。
func TestGeminiToChatRequestMultiTurnRoles(t *testing.T) {
	in := `{"contents":[
		{"parts":[{"text":"q"}]},
		{"parts":[{"text":"a"}],"role":"model"},
		{"parts":[{"text":"q2"}],"role":"user"}
	]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	var got struct {
		Messages []struct {
			Content string `json:"content"`
			Role    string `json:"role"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Messages, 3)
	require.Equal(t, "user", got.Messages[0].Role)
	require.Equal(t, "assistant", got.Messages[1].Role)
	require.Equal(t, "user", got.Messages[2].Role)
	require.Equal(t, "q2", got.Messages[2].Content)
}

// TestGeminiToChatRequestMultimodalInlineData inlineData → chat 的 image_url
// data URL（mimeType 参与拼接；文本与图片进同一个 content part 数组）。
func TestGeminiToChatRequestMultimodalInlineData(t *testing.T) {
	in := `{"contents":[{"parts":[{"text":"what is this"},{"inlineData":{"data":"QUJD","mimeType":"image/png"}}],"role":"user"}]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.Contains(t, string(out), `"image_url":{"url":"data:image/png;base64,QUJD"}`, "data URL 由 mimeType + base64 拼成")
	require.Contains(t, string(out), `{"text":"what is this","type":"text"}`, "文本 part 与图片同数组")
	require.True(t, json.Valid(out))
}

// TestGeminiToChatRequestFileDataDropped fileData（fileUri 形态）在 chat 无载体：
// 丢弃 + 计数（不猜测成 URL —— 那会把 Google 的 file URI 递给上游）。
func TestGeminiToChatRequestFileDataDropped(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"fileData":{"fileUri":"https://x/y.pdf","mimeType":"application/pdf"}},{"text":"hi"}],"role":"user"}]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), "fileUri")
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|fileData"])
}

// TestGeminiToChatRequestTools functionDeclarations → chat tools；toolConfig
// mode 三值映射；Gemini 宿主工具（googleSearch）丢弃 + 计数。
func TestGeminiToChatRequestTools(t *testing.T) {
	in := `{
		"contents":[{"parts":[{"text":"weather?"}],"role":"user"}],
		"tools":[
			{"functionDeclarations":[{"description":"get weather","name":"get_weather","parameters":{"properties":{"city":{"type":"STRING"}},"required":["city"],"type":"OBJECT"}}]},
			{"googleSearch":{}}
		],
		"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}
	}`
	ResetDropCounts()
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	var got struct {
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Parameters  struct {
					Type       string `json:"type"`
					Properties map[string]struct {
						Type string `json:"type"`
					} `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice string `json:"tool_choice"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Tools, 1, "googleSearch 不是 chat 工具，必须丢弃")
	require.Equal(t, "function", got.Tools[0].Type)
	require.Equal(t, "get_weather", got.Tools[0].Function.Name)
	require.Equal(t, "get weather", got.Tools[0].Function.Description)
	require.Equal(t, "object", got.Tools[0].Function.Parameters.Type, "OpenAPI 大写 type → JSON Schema 小写")
	require.Equal(t, "string", got.Tools[0].Function.Parameters.Properties["city"].Type)
	require.Equal(t, "auto", got.ToolChoice)
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|googleSearch"])
}

// TestGeminiToChatRequestToolChoiceModes ANY/NONE 两档（ANY + 单函数名 → 收敛成
// 具体函数选择）。
func TestGeminiToChatRequestToolChoiceModes(t *testing.T) {
	base := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"tools":[{"functionDeclarations":[{"name":"f"}]}],"toolConfig":{"functionCallingConfig":%s}}`
	cases := []struct{ name, cfg, want string }{
		{"ANY", `{"mode":"ANY"}`, `"required"`},
		{"ANY_one", `{"allowedFunctionNames":["f"],"mode":"ANY"}`, `{"function":{"name":"f"},"type":"function"}`},
		{"NONE", `{"mode":"NONE"}`, `"none"`},
	}
	for _, tc := range cases {
		out, err := ConvertRequest([]byte(fmt.Sprintf(base, tc.cfg)), geminiDir)
		require.NoError(t, err, tc.name)
		var got struct {
			ToolChoice json.RawMessage `json:"tool_choice"`
		}
		require.NoError(t, json.Unmarshal(out, &got), tc.name)
		require.Equal(t, tc.want, string(got.ToolChoice), tc.name)
	}
}

// TestGeminiToChatRequestFunctionCallRoundTrip model 轮 functionCall →
// assistant.tool_calls（id 自造 call_N），user 轮 functionResponse → role:"tool"
// 并按 name + 出现顺序回配同一个 id。
func TestGeminiToChatRequestFunctionCallRoundTrip(t *testing.T) {
	in := `{"contents":[
		{"parts":[{"text":"call it"}],"role":"user"},
		{"parts":[{"functionCall":{"args":{"city":"SH"},"name":"get_weather"}}],"role":"model"},
		{"parts":[{"functionResponse":{"name":"get_weather","response":{"temp":21}}}],"role":"user"}
	]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	var got struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Content    string `json:"content"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Messages, 3)
	asst := got.Messages[1]
	require.Equal(t, "assistant", asst.Role)
	require.Len(t, asst.ToolCalls, 1)
	require.Equal(t, "call_1", asst.ToolCalls[0].ID, "Gemini 无 id ⇒ 自造 call_<序号>")
	require.Equal(t, "get_weather", asst.ToolCalls[0].Function.Name)
	require.JSONEq(t, `{"city":"SH"}`, asst.ToolCalls[0].Function.Arguments, "args 对象 → arguments 字符串")
	tool := got.Messages[2]
	require.Equal(t, "tool", tool.Role)
	require.Equal(t, "call_1", tool.ToolCallID, "functionResponse 按 name + 顺序回配")
	require.JSONEq(t, `{"temp":21}`, tool.Content)
}

// TestGeminiToChatRequestGenerationConfig 采样/上限/停因/结构化输出/思考预算的
// 落点（逐项对 matrix D4）。
func TestGeminiToChatRequestGenerationConfig(t *testing.T) {
	in := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{
		"candidateCount":2,"frequencyPenalty":0.5,"maxOutputTokens":64,"presencePenalty":0.25,
		"responseMimeType":"application/json","responseSchema":{"properties":{"a":{"type":"STRING"}},"type":"OBJECT"},
		"seed":7,"stopSequences":["A","B"],"temperature":0.3,"thinkingConfig":{"thinkingBudget":2048},"topK":40,"topP":0.9
	}}`
	ResetDropCounts()
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	var got struct {
		MaxTokens       int64    `json:"max_tokens"`
		N               int64    `json:"n"`
		FreqPenalty     float64  `json:"frequency_penalty"`
		PresPenalty     float64  `json:"presence_penalty"`
		ReasoningEffort string   `json:"reasoning_effort"`
		Seed            int64    `json:"seed"`
		Stop            []string `json:"stop"`
		Temp            float64  `json:"temperature"`
		TopP            float64  `json:"top_p"`
		ResponseFormat  struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Name   string `json:"name"`
				Schema struct {
					Type string `json:"type"`
				} `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Equal(t, int64(64), got.MaxTokens)
	require.Equal(t, int64(2), got.N, "candidateCount → n（同义映射）")
	require.Equal(t, 0.5, got.FreqPenalty)
	require.Equal(t, 0.25, got.PresPenalty)
	require.Equal(t, "medium", got.ReasoningEffort, "thinkingBudget 2048 → medium")
	require.Equal(t, int64(7), got.Seed)
	require.Equal(t, []string{"A", "B"}, got.Stop)
	require.Equal(t, 0.3, got.Temp)
	require.Equal(t, 0.9, got.TopP)
	require.Equal(t, "json_schema", got.ResponseFormat.Type)
	require.Equal(t, "response", got.ResponseFormat.JSONSchema.Name)
	require.Equal(t, "object", got.ResponseFormat.JSONSchema.Schema.Type)
	counts := DropCounts()
	require.Equal(t, int64(1), counts["gemini_to_chat|req|topK"], "topK 无 chat 字段：丢弃 + 计数")
	require.NotContains(t, counts, "gemini_to_chat|req|candidateCount", "candidateCount→n 是同义映射，不计丢")
}

// TestGeminiToChatRequestThoughtBits thought / thoughtSignature 两个注解键与
// executableCode/codeExecutionResult 两个宿主 part：全部丢弃 + 计数（matrix D4）。
func TestGeminiToChatRequestThoughtBits(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[
		{"parts":[{"text":"plan","thought":true,"thoughtSignature":"c2lnbmF0dXJl"},{"executableCode":{"code":"print(1)","language":"PYTHON"}},{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"1"}}],"role":"model"}
	]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), "c2lnbmF0dXJl", "thoughtSignature 与账号绑定，跨账号透传必 400")
	require.NotContains(t, string(out), "print(1)")
	counts := DropCounts()
	require.Equal(t, int64(1), counts["gemini_to_chat|req|parts_thought"])
	require.Equal(t, int64(1), counts["gemini_to_chat|req|thoughtSignature"])
	require.Equal(t, int64(1), counts["gemini_to_chat|req|executableCode"])
	require.Equal(t, int64(1), counts["gemini_to_chat|req|codeExecutionResult"])
}

// TestGeminiToChatRequestSafetySettingsDropped 顶层 safetySettings 无 chat 载体：
// 丢弃 + 计数（A14 必计项之一）。
func TestGeminiToChatRequestSafetySettingsDropped(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"safetySettings":[{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_NONE"}]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), "HARM_CATEGORY_HATE_SPEECH")
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|safetySettings"])
}

// TestGeminiToChatRequestStopTruncated 超过 chat 上限 4 条停止序列：截断 + 计数
// （matrix D4 `stop_truncated`），不整单失败。
func TestGeminiToChatRequestStopTruncated(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"stopSequences":["1","2","3","4","5"]}}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	var got struct {
		Stop []string `json:"stop"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Stop, 4)
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|stop_truncated"])
}

// TestGeminiToChatRequestSchemaCleaned responseSchema 按 AI Studio 白名单清洗：
// 白名单外的关键字（$ref/propertyNames/additionalProperties）丢弃 + 计数。
func TestGeminiToChatRequestSchemaCleaned(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"responseMimeType":"application/json","responseSchema":{"additionalProperties":false,"properties":{"a":{"$ref":"#/x"}},"propertyNames":{"pattern":"^a"},"type":"OBJECT"}}}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), "$ref")
	require.NotContains(t, string(out), "propertyNames")
	require.NotContains(t, string(out), "additionalProperties")
	counts := DropCounts()
	require.Equal(t, int64(1), counts["gemini_to_chat|req|schema.$ref"])
	require.Equal(t, int64(1), counts["gemini_to_chat|req|schema.propertyNames"])
	require.Equal(t, int64(1), counts["gemini_to_chat|req|schema.additionalProperties"])
}

// TestGeminiToChatRequestNoStreamAndNoDecodeLeak 请求侧硬约束：**不写 stream**
// （gemini 的 stream 在 URL，由 convertedCaller 的 setStreamAndModel 注入）、
// **不出现 chat 专属键**（contents/systemInstruction 不得泄漏进 messages）。
func TestGeminiToChatRequestNoStreamAndNoDecodeLeak(t *testing.T) {
	out, err := ConvertRequest([]byte(geminiContractFixtures()["req_text"]), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), `"stream"`, "stream 由上游调用器注入，转换器不写")
	require.NotContains(t, string(out), "contents")
	require.NotContains(t, string(out), "systemInstruction")
}

// TestGeminiResponseFormatJSONWithoutSchema P6 评审 #5：只说「要 JSON」不给 schema
// 时必须退回 `{"type":"json_object"}`——旧实现产出
// `{"json_schema":{"name":"response"},"type":"json_schema"}` 缺必填 `schema`，
// 本仓校验（chat_resp.go 的 response_format）与上游都判非法。
func TestGeminiResponseFormatJSONWithoutSchema(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"responseMimeType":"application/json"}}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.Equal(t, "json_object", gjson.GetBytes(out, "response_format.type").String(), string(out))
	require.False(t, gjson.GetBytes(out, "response_format.json_schema").Exists(),
		"无 schema 时不得写 json_schema（缺必填 schema ⇒ 上游 400）")
	require.Empty(t, DropCounts(), "纯缺省不产生丢弃计数")
}

// TestGeminiResponseFormatJsonSchemaAlt `responseJsonSchema`（JSON Schema 方言的
// 别名载体）并入同一个 `schema`；两者同时出现时以 `responseSchema` 为准，另一份
// 无法承载 ⇒ 计数。
func TestGeminiResponseFormatJsonSchemaAlt(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":{"type":"object","properties":{"a":{"type":"string"}}}}}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.Equal(t, "json_schema", gjson.GetBytes(out, "response_format.type").String(), string(out))
	require.Equal(t, "object", gjson.GetBytes(out, "response_format.json_schema.schema.type").String())
	require.Equal(t, "string", gjson.GetBytes(out, "response_format.json_schema.schema.properties.a.type").String())

	// 两个载体同时出现：responseSchema 胜出，responseJsonSchema 计数丢弃。
	ResetDropCounts()
	both := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"responseMimeType":"application/json","responseSchema":{"type":"OBJECT","properties":{"b":{"type":"STRING"}}},"responseJsonSchema":{"type":"object","properties":{"a":{"type":"string"}}}}}`
	out, err = ConvertRequest([]byte(both), geminiDir)
	require.NoError(t, err)
	require.True(t, gjson.GetBytes(out, "response_format.json_schema.schema.properties.b").Exists(), string(out))
	require.False(t, gjson.GetBytes(out, "response_format.json_schema.schema.properties.a").Exists())
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|responseJsonSchema"])

	// 非对象（无法承载）：计数 + 退回 json_object。
	ResetDropCounts()
	bad := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":true}}`
	out, err = ConvertRequest([]byte(bad), geminiDir)
	require.NoError(t, err)
	require.Equal(t, "json_object", gjson.GetBytes(out, "response_format.type").String(), string(out))
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|responseJsonSchema"])
}

// TestGeminiToChatRequestFunctionResponseInModelTurn P6 评审 #6：model 轮里的
// `functionResponse` 是**非规范**形态（官方只允许出现在 user 轮），chat 无载体
// ⇒ 必须计数（旧实现静默丢，与 user 轮里非规范 functionCall 的计数口径不一致）。
func TestGeminiToChatRequestFunctionResponseInModelTurn(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"functionResponse":{"name":"get_weather","response":{"ok":true}}}],"role":"model"}]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), `"role":"tool"`, "model 轮的 functionResponse 不得变成 tool 消息")
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|functionResponse"])
}

// TestGeminiToChatRequestPartAnnotationDrops P6 评审 #8b：part 级注解键
// mediaResolution / videoMetadata 在 chat 无载体 ⇒ 丢弃 + 计数。
func TestGeminiToChatRequestPartAnnotationDrops(t *testing.T) {
	ResetDropCounts()
	in := `{"contents":[{"parts":[{"text":"x","mediaResolution":"MEDIA_RESOLUTION_HIGH","videoMetadata":{"fps":24}}],"role":"user"}]}`
	out, err := ConvertRequest([]byte(in), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), "MEDIA_RESOLUTION_HIGH")
	require.NotContains(t, string(out), "fps")
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|mediaResolution"])
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|req|videoMetadata"])
}

// TestGeminiSchemaDropKeysBounded P7b 评审 Critical：schema 清洗的计数键**不得**
// 含客户端可控字符串。
//
// 缺陷形态：`noteReqDrop(geminiDir, "schema."+key)` —— `key` 是客户端自造的任意
// 关键字，一条请求塞 5 万个就能让 `dropCounters`（包级 sync.Map，永不回收）与
// cmd/server 的 WARN 去重表各涨 5 万条（堆 +8 MiB / 5 万行日志）；body 上限
// 64 MiB ⇒ 单请求可造 ~900 MiB 常驻，只有重启能回收。
//
// 断言：键集合**有界**（未知关键字全部折进 `schema.other`），计数正确，且不出现
// `schema.<客户端字节>` 形态的键。
func TestGeminiSchemaDropKeysBounded(t *testing.T) {
	ResetDropCounts()
	const n = 1000
	var b strings.Builder
	b.WriteString(`{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"OBJECT"`)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `,"zz_client_kw_%04d":{"type":"STRING"}`, i)
	}
	b.WriteString(`}}]}]}`)

	out, err := ConvertRequest([]byte(b.String()), geminiDir)
	require.NoError(t, err)
	require.NotContains(t, string(out), "zz_client_kw", "未知关键字不得进产物")
	counts := DropCounts()
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	// 用 len() 而非 require.Len：后者会把整个切片打进失败输出（1000 个键刷屏）。
	require.Equal(t, 1, len(keys), "键集合必须有界（未知关键字只能落进 schema.other），前 3：%v",
		keys[:min(3, len(keys))])
	require.Equal(t, int64(n), counts["gemini_to_chat|req|schema.other"])
	for k := range counts {
		require.NotContains(t, k, "zz_client_kw", "计数键不得含客户端字节：%s", k)
	}

	// 固定清单内的已知关键字仍逐键计数（有界：清单本身是常量）。
	ResetDropCounts()
	known := `{"contents":[{"parts":[{"text":"x"}],"role":"user"}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"$ref":"#/x","additionalProperties":false,"type":"OBJECT"}}]}]}`
	_, err = ConvertRequest([]byte(known), geminiDir)
	require.NoError(t, err)
	counts = DropCounts()
	require.Equal(t, int64(1), counts["gemini_to_chat|req|schema.$ref"])
	require.Equal(t, int64(1), counts["gemini_to_chat|req|schema.additionalProperties"])
	require.NotContains(t, counts, "gemini_to_chat|req|schema.other", "清单内关键字不得折进 other")
}

// geminiGoldenDir gemini→chat 请求侧的字节 golden 目录（T2a / A1）。
//
// 为什么另起一套而不并进 testdata/golden：A1 要求钉住的是**重构前的产物字节**
// （visitor + 发射器重构不得改变 gemini_to_chat 的输出），而既有 golden 语料
// （goldenCases）与它的 reviewed.tsv 登记机制面向"转换语义"用例；混进去会让
// 重构与规格变更纠缠。输入是 .json、期望是 .want，二者都在 git 里。
const geminiGoldenDir = "testdata/gemini"

// geminiGoldenCorpus A1 的 11 类输入（system 单/多段合并为一类；工具声明 +
// toolConfig 三模式拆成三份文件；另加 functionCall/functionResponse 往返作为
// 第 12 类加固）。**用例名顺序写死**：新增/删除输入必须同时改这里的清单与
// TestGeminiToChatRequestByteGolden 的条数断言。
func geminiGoldenCorpus() []string {
	return []string{
		"system_escapes",     // 多段 system + \u00e9 / \/ 转义
		"numbers_raw",        // 0.950 / 1e-3 非规范数字原样透传
		"multi_turn_roles",   // 多轮 + 相邻同 role + 缺省 role + part 注解键
		"image_inline",       // inlineData{mimeType:image/*} → image_url data URL
		"inline_nonimage",    // 非图 inlineData / 非 base64 data（丢弃 + 计数）
		"file_data",          // fileData（chat 无载体：丢弃 + 计数）
		"tools_auto",         // 工具声明 + toolConfig AUTO + googleSearch 丢弃
		"tools_none",         // toolConfig NONE + urlContext 丢弃
		"tools_any",          // toolConfig ANY + 单函数名收敛
		"thinking",           // thinkingConfig → reasoning_effort + includeThoughts 计数
		"response_schema",    // responseSchema 白名单清洗（schema.$ref 等）
		"top_level_reserved", // safetySettings/cachedContent/responseModalities/imageConfig/topK
		"function_roundtrip", // functionCall → tool_calls（call_<n>）+ functionResponse 回配 + 孤儿
	}
}

// TestGeminiToChatRequestByteGolden A1：gemini_to_chat 请求侧**输出字节**的
// 字节级 golden（T2a 把遍历收敛成 visitor 之后必须逐字节不变）。
//
// 期望产物的产生方式（spec A1）：在 BASE（`7981cab8`，本分支起点）工作树上
// 临时拷入本测试与 testdata/gemini/*.json →
// `GEMINI_GOLDEN_UPDATE=1 go test ./internal/protoconv/ -run TestGeminiToChatRequestByteGolden`
// → 取回 *.want → 删除临时文件。**禁止**用 GEMINI_GOLDEN_UPDATE=1 重采：
// 期望字节就是"重构前行为"的定义，重采等于把重构改坏变成期望改对。
func TestGeminiToChatRequestByteGolden(t *testing.T) {
	names := geminiGoldenCorpus()
	require.Len(t, names, 13, "语料条数写死：新增/删除输入必须同时改清单与实现报告")
	update := os.Getenv("GEMINI_GOLDEN_UPDATE") == "1"
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			in, err := os.ReadFile(filepath.Join(geminiGoldenDir, name+".json"))
			require.NoError(t, err, "输入文件缺失：%s/%s.json", geminiGoldenDir, name)
			ResetDropCounts()
			out, err := ConvertRequest(in, domain.ProtocolConvertGeminiToChat)
			require.NoError(t, err)
			require.True(t, json.Valid(out), "产物必须是合法 JSON：%s", out)
			path := filepath.Join(geminiGoldenDir, name+".want")
			if update {
				require.NoError(t, os.WriteFile(path, out, 0o644))
				return
			}
			want, err := os.ReadFile(path)
			require.NoError(t, err, "期望文件缺失：%s（先按 A1 的 BASE 流程生成，禁止手写）", path)
			require.Equal(t, string(want), string(out),
				"gemini→chat 请求侧输出字节必须与重构前逐字节一致（%s）", name)
		})
	}
}

// BenchmarkGeminiToChatRequest A17：遍历收敛的分配面门禁（BASE 与 HEAD 各跑，
// 判据 allocs/op 相同、ns/op ≤ +15%）。语料取 function_roundtrip（工具调用 +
// 多轮 + 丢弃计数，覆盖 visitor 的两类回调）与 multi_turn_roles（纯文本多轮）。
func BenchmarkGeminiToChatRequest(b *testing.B) {
	for _, name := range []string{"function_roundtrip", "multi_turn_roles"} {
		in, err := os.ReadFile(filepath.Join(geminiGoldenDir, name+".json"))
		if err != nil {
			b.Fatalf("读取基准语料 %s: %v", name, err)
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := ConvertRequest(in, domain.ProtocolConvertGeminiToChat); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestGeminiNewDropKeysExclusiveToMess A12（spec gemini-to-mess §4.5）：7 个新键
// **只有** `gemini_to_mess` 会发射——chat / resp 两个既有目标的键集合零变化
// （新增枚举值只加常量与本方向的发射点，不动既有计数行为）。
//
// 用**同一份**"全触发"输入喂三个方向：既有两方向的键集合里不得出现任何一个新键。
func TestGeminiNewDropKeysExclusiveToMess(t *testing.T) {
	newKeys := []string{
		"thinkingBudget", "responseSchema", "seed", "presencePenalty",
		"frequencyPenalty", "server_tool_use", "citations",
	}
	req := `{"contents":[{"role":"user","parts":[{"text":"q"}]},
		{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"f","response":{}}}]}],
		"generationConfig":{"seed":7,"presencePenalty":0.1,"frequencyPenalty":0.2,
			"maxOutputTokens":1024,"thinkingConfig":{"thinkingBudget":4096},
			"responseMimeType":"application/json"}}`
	resp := `{"id":"msg_1","type":"message","role":"assistant","model":"m","stop_reason":"end_turn",
		"content":[{"type":"text","text":"x"},{"type":"server_tool_use","id":"s","name":"w"},
			{"type":"web_search_tool_result"}]}`
	for _, dir := range []domain.ProtocolConvert{
		domain.ProtocolConvertGeminiToChat,
		domain.ProtocolConvertGeminiToResp,
	} {
		ResetDropCounts()
		_, err := ConvertRequest([]byte(req), dir)
		require.NoError(t, err, "%s", dir)
		_, err = ConvertResponse([]byte(resp), dir)
		require.NoError(t, err, "%s", dir)
		for k := range DropCounts() {
			require.True(t, strings.HasPrefix(k, string(dir)+"|"), "计数键方向错挂：%q（%s）", k, dir)
			for _, nk := range newKeys {
				require.NotEqual(t, nk, k[strings.LastIndex(k, "|")+1:],
					"%s 不得发射 T2b 的新键 %q（既有方向键集合零变化）", dir, nk)
			}
		}
	}
}
