// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// chat_to_gemini 三面（spec chat-to-gemini §4.4/§4.5/§4.6）。用例是**固定 JSON
// 字面量**（不现编、不拼字符串）：请求面逐键断言产物字节语义，响应面断言客户端
// chat 契约字段，流式面断言帧序列。
//
// 丢弃归因的断言用 `DropCounts()` 的快照差（键 = "<方向>|<面>|<字段>"）：只判
// 「该键涨了」，不判全局总数——计数是进程级全局量，判总数会与其它用例互斥。

const geminiDirKey = "chat_to_gemini"

// dropDelta 执行 fn 并返回期间增长的丢弃计数（键 → 增量）。
func dropDelta(t *testing.T, fn func()) map[string]int64 {
	t.Helper()
	before := DropCounts()
	fn()
	after := DropCounts()
	out := make(map[string]int64)
	for k, v := range after {
		if d := v - before[k]; d != 0 {
			out[k] = d
		}
	}
	return out
}

// TestChatToGeminiRequestBasic 文本/系统/多轮/参数映射（A6 主体）。
func TestChatToGeminiRequestBasic(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","temperature":0.7,"top_p":0.9,"max_tokens":256,"seed":7,
		"stop":["END","STOP"],"frequency_penalty":0.5,"presence_penalty":0.25,"n":2,
		"messages":[{"role":"system","content":"be nice"},
			{"role":"developer","content":[{"type":"text","text":"dev A"},{"type":"text","text":"dev B"}]},
			{"role":"user","content":"hi"},
			{"role":"assistant","content":"hello"},
			{"role":"user","content":[{"type":"text","text":"again"}]}]}`), domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)

	// generationConfig：逐个参数映射到官方字段名（不是同名字段）。
	require.Equal(t, 0.7, gjson.GetBytes(out, "generationConfig.temperature").Float())
	require.Equal(t, 0.9, gjson.GetBytes(out, "generationConfig.topP").Float())
	require.Equal(t, int64(256), gjson.GetBytes(out, "generationConfig.maxOutputTokens").Int())
	require.Equal(t, int64(7), gjson.GetBytes(out, "generationConfig.seed").Int())
	require.Equal(t, int64(2), gjson.GetBytes(out, "generationConfig.candidateCount").Int())
	require.Equal(t, 0.5, gjson.GetBytes(out, "generationConfig.frequencyPenalty").Float())
	require.Equal(t, 0.25, gjson.GetBytes(out, "generationConfig.presencePenalty").Float())
	require.Equal(t, []string{"END", "STOP"}, stringSlice(out, "generationConfig.stopSequences"))

	// system/developer 折叠进 systemInstruction（`\n` 连接，三段一个 part）。
	require.Equal(t, "be nice\ndev A\ndev B", gjson.GetBytes(out, "systemInstruction.parts.0.text").String())
	require.Len(t, gjson.GetBytes(out, "systemInstruction.parts").Array(), 1, "折叠成一个 part")

	// contents：user/assistant 交替，assistant → role:"model"。
	roles := []string{}
	for _, c := range gjson.GetBytes(out, "contents").Array() {
		roles = append(roles, c.Get("role").String())
	}
	require.Equal(t, []string{"user", "model", "user"}, roles)
	require.Equal(t, "hi", gjson.GetBytes(out, "contents.0.parts.0.text").String())
	require.Equal(t, "hello", gjson.GetBytes(out, "contents.1.parts.0.text").String())
	require.Equal(t, "again", gjson.GetBytes(out, "contents.2.parts.0.text").String())

	// 转换体必须带 model/stream（proxy 的 reqModel / validateNonStreamBody 读它们；
	// 出网前剥离是传输层的责任）——见 spec §4.3。
	require.Equal(t, "m", gjson.GetBytes(out, "model").String())
	require.False(t, gjson.GetBytes(out, "stream").Bool())
}

// stringSlice 取 JSON 字符串数组（测试断言用，避免引入泛型 helper）。
func stringSlice(body []byte, path string) []string {
	arr := gjson.GetBytes(body, path).Array()
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		out = append(out, v.String())
	}
	return out
}

// TestChatToGeminiRequestResponseFormat response_format 两种形态 +
// reasoning_effort 档位（A6：json_schema 走 schema 逆变换单点）。
func TestChatToGeminiRequestResponseFormat(t *testing.T) {
	obj, err := ConvertRequest([]byte(`{"model":"m","response_format":{"type":"json_object"},
		"messages":[{"role":"user","content":"hi"}]}`), domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	require.Equal(t, "application/json", gjson.GetBytes(obj, "generationConfig.responseMimeType").String())
	require.False(t, gjson.GetBytes(obj, "generationConfig.responseSchema").Exists())

	sch, err := ConvertRequest([]byte(`{"model":"m","reasoning_effort":"high",
		"response_format":{"type":"json_schema","json_schema":{"schema":{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false,"$defs":{"x":{"type":"string"}}}}},
		"messages":[{"role":"user","content":"hi"}]}`), domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	// schema 逆变换：type 大写、白名单键保留、$defs/additionalProperties 丢弃。
	require.Equal(t, "OBJECT", gjson.GetBytes(sch, "generationConfig.responseSchema.type").String())
	require.Equal(t, "STRING", gjson.GetBytes(sch, "generationConfig.responseSchema.properties.a.type").String())
	require.False(t, gjson.GetBytes(sch, "generationConfig.responseSchema.additionalProperties").Exists())
	require.False(t, gjson.GetBytes(sch, "generationConfig.responseSchema.$defs").Exists())
	// reasoning_effort=high → thinkingConfig{includeThoughts, thinkingBudget:16384}
	require.True(t, gjson.GetBytes(sch, "generationConfig.thinkingConfig.includeThoughts").Bool())
	require.Equal(t, int64(16384), gjson.GetBytes(sch, "generationConfig.thinkingConfig.thinkingBudget").Int())
}

// TestChatToGeminiRequestTools 工具面：declaration + 三种 tool_choice +
// arguments 非 JSON 的归因（A6）。
func TestChatToGeminiRequestTools(t *testing.T) {
	body := `{"model":"m","messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","content":"","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}},
			{"id":"c2","type":"function","function":{"name":"g","arguments":"not-json"}}]},
		{"role":"tool","tool_call_id":"c1","content":"ok"},
		{"role":"tool","tool_call_id":"ghost","content":"lost"}],
		"tools":[{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object","properties":{"a":{"type":"integer"}}}}},
			{"type":"function","function":{"name":"zero"}},
			{"type":"web_search"}],
		"tool_choice":{"type":"function","function":{"name":"f"}}}`

	var out []byte
	drops := dropDelta(t, func() {
		var err error
		out, err = ConvertRequest([]byte(body), domain.ProtocolConvertChatToGemini)
		require.NoError(t, err)
	})

	decls := gjson.GetBytes(out, "tools.0.functionDeclarations").Array()
	require.Len(t, decls, 2, "非 function 类型的工具无载体（web_search 被丢弃）")
	require.Equal(t, "f", decls[0].Get("name").String())
	require.Equal(t, "INTEGER", decls[0].Get("parameters.properties.a.type").String())
	require.Equal(t, "{\"type\":\"OBJECT\"}", decls[1].Get("parameters").Raw, "零参工具给空对象 schema")

	// assistant 的两个调用 → functionCall parts；非 JSON 参数归 `{}` + 计数。
	parts := gjson.GetBytes(out, "contents.1.parts").Array()
	require.Len(t, parts, 2)
	require.Equal(t, "f", parts[0].Get("functionCall.name").String())
	require.Equal(t, int64(1), parts[0].Get("functionCall.args.a").Int())
	require.Equal(t, "g", parts[1].Get("functionCall.name").String())
	require.Equal(t, "{}", parts[1].Get("functionCall.args").Raw)

	// tool 消息：c1 按 tool_call_id 回配到 f；ghost 找不到函数名 ⇒ 不发 + 归因。
	require.Equal(t, "f", gjson.GetBytes(out, "contents.2.parts.0.functionResponse.name").String())
	require.Equal(t, "ok", gjson.GetBytes(out, "contents.2.parts.0.functionResponse.response.result").String())
	require.Len(t, gjson.GetBytes(out, "contents").Array(), 3, "孤儿 tool 消息整条不发")

	// tool_choice 指定函数 → ANY + allowedFunctionNames。
	require.Equal(t, "ANY", gjson.GetBytes(out, "toolConfig.functionCallingConfig.mode").String())
	require.Equal(t, []string{"f"}, stringSlice(out, "toolConfig.functionCallingConfig.allowedFunctionNames"))

	require.Equal(t, int64(1), drops[geminiDirKey+"|req|tool_arguments_nonjson"])
	require.Equal(t, int64(1), drops[geminiDirKey+"|req|tool_result_orphan"])
	require.Equal(t, int64(1), drops[geminiDirKey+"|req|tool_type"])
}

// TestChatToGeminiRequestImages 图片面：data URL 四种 mime 接受，远端 URL /
// 其它 mime / 未知 part 类型各自归因（A6）。
func TestChatToGeminiRequestImages(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":"what"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},
		{"type":"image_url","image_url":{"url":"https://e.com/i.png"}},
		{"type":"image_url","image_url":{"url":"data:image/gif;base64,QUJD"}},
		{"type":"input_audio","input_audio":{"data":"zzz"}}]}]}`

	var out []byte
	drops := dropDelta(t, func() {
		var err error
		out, err = ConvertRequest([]byte(body), domain.ProtocolConvertChatToGemini)
		require.NoError(t, err)
	})
	parts := gjson.GetBytes(out, "contents.0.parts").Array()
	require.Len(t, parts, 2, "只有 text + 合法 inlineData 两个 part")
	require.Equal(t, "what", parts[0].Get("text").String())
	require.Equal(t, "image/png", parts[1].Get("inlineData.mimeType").String())
	require.Equal(t, "QUJD", parts[1].Get("inlineData.data").String())
	require.Equal(t, int64(1), drops[geminiDirKey+"|req|image_url_remote"])
	require.Equal(t, int64(1), drops[geminiDirKey+"|req|image_data_mime"])
	require.Equal(t, int64(1), drops[geminiDirKey+"|req|part_type"])
}

// TestChatToGeminiRequestDroppedTopKeys 无载体的顶层参数逐个归因（固定键表）。
func TestChatToGeminiRequestDroppedTopKeys(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"top_k":5,"user":"u1","store":true,"service_tier":"auto","parallel_tool_calls":false,
		"metadata":{"a":1},"logprobs":true,"top_logprobs":2,"previous_response_id":"p1",
		"stream_options":{"include_usage":true}}`
	var drops map[string]int64
	drops = dropDelta(t, func() {
		_, err := ConvertRequest([]byte(body), domain.ProtocolConvertChatToGemini)
		require.NoError(t, err)
	})
	for _, k := range []string{"top_k", "user", "store", "service_tier", "parallel_tool_calls",
		"metadata", "logprobs", "top_logprobs", "previous_response_id", "stream_options"} {
		require.Equal(t, int64(1), drops[geminiDirKey+"|req|"+k], "键 %q 必须逐个归因（固定键表）", k)
	}

	// 显式 null 等于没传：不得计 drop（与 default 分支同一道空值门——否则线上
	// 「客户端传了 null」会被误读成「网关丢了配置」）。
	drops = dropDelta(t, func() {
		_, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],
			"stream_options":null,"user":null,"top_k":null,"metadata":null}`),
			domain.ProtocolConvertChatToGemini)
		require.NoError(t, err)
	})
	for _, k := range []string{"stream_options", "user", "top_k", "metadata"} {
		require.Zero(t, drops[geminiDirKey+"|req|"+k], "键 %q 为 null 时不得计数", k)
	}
}

// TestChatToGeminiRequestEmptyContents 无可承载内容 → 普通错误（不是 sentinel）。
func TestChatToGeminiRequestEmptyContents(t *testing.T) {
	_, err := ConvertRequest([]byte(`{"model":"m","messages":[]}`), domain.ProtocolConvertChatToGemini)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnsupportedDirection, "请求体非法不得伪装成 sentinel")
	_, err = ConvertRequest([]byte(`not-json`), domain.ProtocolConvertChatToGemini)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnsupportedDirection)
}

// TestGeminiToChatResponseParts 非流式响应：text/thought/functionCall 投影 +
// finishReason 表 + usage 口径（A7）。
func TestGeminiToChatResponseParts(t *testing.T) {
	body := `{"candidates":[{"content":{"parts":[
			{"text":"think","thought":true},
			{"text":"hello"},
			{"functionCall":{"name":"f","args":{"a":1}}},
			{"inlineData":{"mimeType":"image/png","data":"QUJD"}}],"role":"model"},
		"finishReason":"MAX_TOKENS","index":0}],
		"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":5,"cachedContentTokenCount":40,"totalTokenCount":125},
		"modelVersion":"gemini-2.5-pro","responseId":"r1"}`

	var out []byte
	var drops map[string]int64
	drops = dropDelta(t, func() {
		var err error
		out, err = ConvertResponse([]byte(body), domain.ProtocolConvertChatToGemini)
		require.NoError(t, err)
	})
	require.Equal(t, "r1", gjson.GetBytes(out, "id").String())
	require.Equal(t, "chat.completion", gjson.GetBytes(out, "object").String())
	require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(out, "model").String())
	require.Equal(t, "hello", gjson.GetBytes(out, "choices.0.message.content").String())
	require.Equal(t, "think", gjson.GetBytes(out, "choices.0.message.reasoning_content").String())
	require.Equal(t, "tool_calls", gjson.GetBytes(out, "choices.0.finish_reason").String(),
		"有 functionCall 时停因优先 tool_calls（即便上游给 MAX_TOKENS）")
	require.Equal(t, "f", gjson.GetBytes(out, "choices.0.message.tool_calls.0.function.name").String())
	require.Equal(t, `{"a":1}`, gjson.GetBytes(out, "choices.0.message.tool_calls.0.function.arguments").String())
	require.Equal(t, "call_0", gjson.GetBytes(out, "choices.0.message.tool_calls.0.id").String())
	require.Equal(t, "function", gjson.GetBytes(out, "choices.0.message.tool_calls.0.type").String())

	// usage：gross prompt（100，含缓存 40）、输出含 thoughts（20+5）、total 自算。
	require.Equal(t, int64(100), gjson.GetBytes(out, "usage.prompt_tokens").Int())
	require.Equal(t, int64(25), gjson.GetBytes(out, "usage.completion_tokens").Int())
	require.Equal(t, int64(125), gjson.GetBytes(out, "usage.total_tokens").Int())
	require.Equal(t, int64(40), gjson.GetBytes(out, "usage.prompt_tokens_details.cached_tokens").Int())

	require.Equal(t, int64(1), drops[geminiDirKey+"|resp|parts_inline_data"])
}

// TestGeminiToChatResponseToolCallWinsFinish 有 functionCall 时停因必须是
// tool_calls（与 chat 契约一致），即便上游给了 STOP。
func TestGeminiToChatResponseToolCallWinsFinish(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f"}}]},"finishReason":"STOP"}]}`),
		domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	require.Equal(t, "tool_calls", gjson.GetBytes(out, "choices.0.finish_reason").String())
	require.Equal(t, "{}", gjson.GetBytes(out, "choices.0.message.tool_calls.0.function.arguments").String(), "缺 args ⇒ {}")
	require.Equal(t, "", gjson.GetBytes(out, "choices.0.message.content").String())
}

// TestGeminiToChatResponseBlocked promptFeedback.blockReason + 0 候选 ⇒ 200 +
// content_filter 空消息 + 归因（不伪造内容）。
func TestGeminiToChatResponseBlocked(t *testing.T) {
	var out []byte
	var drops map[string]int64
	drops = dropDelta(t, func() {
		var err error
		out, err = ConvertResponse([]byte(`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":9}}`),
			domain.ProtocolConvertChatToGemini)
		require.NoError(t, err)
	})
	require.Equal(t, "content_filter", gjson.GetBytes(out, "choices.0.finish_reason").String())
	require.Equal(t, "assistant", gjson.GetBytes(out, "choices.0.message.role").String())
	require.False(t, gjson.GetBytes(out, "choices.0.message.content").Exists(), "拦下时不得伪造内容")
	// 拦截响应 = 上游没产出任何 token ⇒ 用量记 0（spec §4.3/§4.5）。
	require.Equal(t, int64(0), gjson.GetBytes(out, "usage.prompt_tokens").Int(),
		"promptFeedback 拦截时用量归零（不得把 promptTokenCount 当消耗）")
	require.Equal(t, int64(0), gjson.GetBytes(out, "usage.completion_tokens").Int())
	require.Equal(t, int64(1), drops[geminiDirKey+"|resp|prompt_feedback_block"])
}

// TestGeminiToChatResponseNoCandidates 无候选也无 blockReason：仍给一条 stop 的
// 空 choices（chat 客户端按 choices[0] 取值，不能是空数组）。
func TestGeminiToChatResponseNoCandidates(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`),
		domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	require.Len(t, gjson.GetBytes(out, "choices").Array(), 1)
	require.Equal(t, "stop", gjson.GetBytes(out, "choices.0.finish_reason").String())
}

// TestChatToGeminiFinishReasonTable 全 23 值表的映射（唯一表；改表必须同改这里）。
func TestChatToGeminiFinishReasonTable(t *testing.T) {
	cases := []struct {
		gem, chat string
		toolCall  bool
	}{
		{"STOP", "stop", false},
		{"MAX_TOKENS", "length", false},
		{"SAFETY", "content_filter", false},
		{"RECITATION", "content_filter", false},
		{"LANGUAGE", "content_filter", false},
		{"BLOCKLIST", "content_filter", false},
		{"PROHIBITED_CONTENT", "content_filter", false},
		{"SPII", "content_filter", false},
		{"IMAGE_SAFETY", "content_filter", false},
		{"IMAGE_PROHIBITED_CONTENT", "content_filter", false},
		{"IMAGE_RECITATION", "content_filter", false},
		{"PUP_LIMITED_DISABLED", "content_filter", false},
		{"MALFORMED_FUNCTION_CALL", "stop", false},
		{"UNEXPECTED_TOOL_CALL", "stop", false},
		{"TOO_MANY_TOOL_CALLS", "stop", false},
		{"MALFORMED_RESPONSE", "stop", false},
		{"ESCALATION", "stop", false},
		{"IMAGE_OTHER", "stop", false},
		{"NO_IMAGE", "stop", false},
		{"CONTINUATION", "stop", false},
		{"MISSING_THOUGHT_SIGNATURE", "stop", false},
		{"OTHER", "stop", false},
		{"FINISH_REASON_UNSPECIFIED", "stop", false},
		// 空值（上游没给）也落 stop：不冒充 content_filter。
		{"", "stop", false},
		// tool_calls 优先（上游给了 STOP 但发过 functionCall）。
		{"STOP", "tool_calls", true},
		{"SAFETY", "tool_calls", true},
		// A5 修复点：工具异常族 + 有 functionCall ⇒ 值仍然覆盖成 tool_calls，
		// 但 `drop` **必须**照表计数（此前 hasToolCall 前置返回把计数吞掉）。
		{"MALFORMED_FUNCTION_CALL", "tool_calls", true},
	}
	require.Len(t, geminiFinishRows, 23, "官方 23 个 finishReason 值必须全在表里（唯一一张表）")
	for _, tc := range cases {
		require.Equal(t, tc.chat, geminiChatFinishOf(tc.gem, domain.ProtocolConvertChatToGemini, tc.toolCall),
			"finishReason %q（hasToolCall=%v）", tc.gem, tc.toolCall)
	}
}

// TestGeminiChatFinishOfDropCounts A5（chat 面）：计数规则与另两面**同口径**——
// 表里的族键恒计一次、未知值计 `finish_reason_unmapped`、空串（上游没给）不计数，
// 且计数与 `hasToolCall` 覆盖无关（覆盖在计数之后）。
func TestGeminiChatFinishOfDropCounts(t *testing.T) {
	const key = "|resp|"
	cases := []struct {
		reason string
		tool   bool
		want   string // 期望的计数键（"" = 不计数）
	}{
		{"STOP", false, ""},
		{"STOP", true, ""},
		{"SAFETY", true, ""},
		{"MALFORMED_FUNCTION_CALL", false, geminiRespDropToolAnomaly},
		{"MALFORMED_FUNCTION_CALL", true, geminiRespDropToolAnomaly}, // 修复点：覆盖后仍计数
		{"TOO_MANY_TOOL_CALLS", true, geminiRespDropToolAnomaly},
		{"MALFORMED_RESPONSE", true, geminiRespDropDegraded},
		{"MISSING_THOUGHT_SIGNATURE", true, geminiRespDropDegraded},
		// 未知值：三面统一 `finish_reason_unmapped`（chat 面此前静默落 stop）。
		{"NO_SUCH_REASON", false, geminiRespDropFinishUnmapped},
		{"NO_SUCH_REASON", true, geminiRespDropFinishUnmapped},
		// 空串：上游没给停因，不是"未知枚举"⇒ 不计数。
		{"", false, ""},
		{"", true, ""},
	}
	for _, tc := range cases {
		ResetDropCounts()
		geminiChatFinishOf(tc.reason, domain.ProtocolConvertChatToGemini, tc.tool)
		if tc.want == "" {
			require.Empty(t, DropCounts(), "finishReason %q（hasToolCall=%v）：不该计数", tc.reason, tc.tool)
			continue
		}
		require.Equal(t, int64(1),
			DropCounts()[string(domain.ProtocolConvertChatToGemini)+key+tc.want],
			"finishReason %q（hasToolCall=%v）", tc.reason, tc.tool)
	}
}

// TestGeminiChatStreamTrace 流式面：增量帧 + functionCall 两帧 + 终态三帧序列
// （A8）。逐帧喂给 StreamMapper，断言**逐帧**产物（不只看拼接后的全文）。
func TestGeminiChatStreamTrace(t *testing.T) {
	ResetDropCounts()
	m := NewStreamMapper(domain.ProtocolConvertChatToGemini)

	frames := []struct {
		data   string
		want   []string // 期望该帧产物包含的片段（空 = 该帧应被丢弃）
		finish string
	}{
		{data: `{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro"}`,
			want: []string{`"content":"he"`, `"model":"gemini-2.5-pro"`}},
		{data: `{"candidates":[{"content":{"parts":[{"text":"think","thought":true}],"role":"model"},"index":0}]}`,
			want: []string{`"reasoning_content":"think"`}},
		{data: `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"a":1}}}],"role":"model"},"index":0}]}`,
			want: []string{`"name":"f"`, `"arguments":"{\"a\":1}"`, `"id":"call_0"`}},
		{data: `{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"finishReason":"STOP","index":0}],
			"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"cachedContentTokenCount":3}}`,
			want: []string{`"finish_reason":"tool_calls"`, `"prompt_tokens":10`, `"completion_tokens":6`,
				`"choices":[]`, "data: [DONE]\n\n"}},
	}
	var all []string
	for i, f := range frames {
		out, drop := m.Map("", []byte(f.data))
		if len(f.want) == 0 {
			require.True(t, drop, "帧 %d 应被丢弃", i)
			continue
		}
		for _, w := range f.want {
			require.Contains(t, string(out), w, "帧 %d 产物缺少 %q：%s", i, w, out)
		}
		all = append(all, string(out))
	}
	joined := ""
	for _, s := range all {
		joined += s
	}
	require.Equal(t, 1, countOccurrences(joined, "data: [DONE]"), "终态序列恰好一次")
	require.Equal(t, 1, countOccurrences(joined, `"finish_reason":"tool_calls"`), "finish 帧恰好一次")

	// Finish 在已交付终态后必须**空返回**（不乱发第二条 [DONE]）。
	require.Empty(t, m.Finish())
}

// TestGeminiChatStreamEOFWithoutFinish 上游不发 finishReason 就 EOF：
// Finish() 补三帧终态（停因按 stop，不冒充 content_filter）。
func TestGeminiChatStreamEOFWithoutFinish(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertChatToGemini)
	_, drop := m.Map("", []byte(`{"candidates":[{"content":{"parts":[{"text":"hi"}]},"index":0}]}`))
	require.False(t, drop)
	fin := m.Finish()
	require.Contains(t, string(fin), `"finish_reason":"stop"`)
	require.Contains(t, string(fin), `"choices":[]`)
	require.True(t, hasSuffix(string(fin), "data: [DONE]\n\n"))
	require.Empty(t, m.Finish(), "Finish 幂等")
}

// TestGeminiChatStreamDoneMarkerAndTerminalDrop 非规范上游的 `[DONE]`、终态后的
// 帧、非法 JSON 帧一律丢弃，且**每类都计数**（静默丢是错的：线上无法区分「换算
// 错」与「上游异常」）。
func TestGeminiChatStreamDoneMarkerAndTerminalDrop(t *testing.T) {
	ResetDropCounts()
	m := NewStreamMapper(domain.ProtocolConvertChatToGemini)
	out, drop := m.Map("", []byte(`[DONE]`))
	require.True(t, drop)
	require.Empty(t, out)
	require.Equal(t, int64(1), DropCounts()[geminiDirKey+"|resp|done_marker"])

	m2 := NewStreamMapper(domain.ProtocolConvertChatToGemini)
	_, _ = m2.Map("", []byte(`{"candidates":[{"content":{"parts":[{"text":"x"}]},"finishReason":"STOP","index":0}]}`))
	out2, drop2 := m2.Map("", []byte(`{"candidates":[{"content":{"parts":[{"text":"late"}]},"index":0}]}`))
	require.True(t, drop2, "终态之后的帧必须丢弃")
	require.Empty(t, out2)
	require.Equal(t, int64(1), DropCounts()[geminiDirKey+"|resp|frame_after_terminal"],
		"终态后帧必须计 frame_after_terminal（不是静默丢）")

	m3 := NewStreamMapper(domain.ProtocolConvertChatToGemini)
	out3, drop3 := m3.Map("", []byte(`{"candidates":[{"content":`))
	require.True(t, drop3)
	require.Empty(t, out3)
	require.Equal(t, int64(1), DropCounts()[geminiDirKey+"|resp|frame_invalid_json"],
		"非法 JSON 帧必须计 frame_invalid_json（不得透传垃圾）")
}

// TestGeminiChatStreamUsagePartialFrames C1 回归靶：usageMetadata 是**累计值**，
// 逐字段存在才覆盖。三种错法各一条（都是评审给出的真实输入）：
//
//	① 帧1 有输出 + 帧2 只回 prompt ⇒ 输出不得归零（否则少收）；
//	② 帧1 有 cached + 帧2 无该键 ⇒ 缓存命中不得丢（否则净额回 gross，多收）；
//	③ 任一帧 `usageMetadata:{}` ⇒ 三值不得清零。
func TestGeminiChatStreamUsagePartialFrames(t *testing.T) {
	t.Run("output_survives_prompt_only_frame", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertChatToGemini)
		_, _ = m.Map("", []byte(`{"candidates":[{"content":{"parts":[{"text":"a"}]},"index":0}],
			"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":500}}`))
		// 帧2：只有 promptTokenCount（上游常见的"末帧重报输入"）。
		out, _ := m.Map("", []byte(`{"candidates":[{"finishReason":"STOP","index":0}],
			"usageMetadata":{"promptTokenCount":1000}}`))
		joined := string(out) + string(m.Finish())
		require.Contains(t, joined, `"completion_tokens":500`, "帧2 只回 prompt 不得把输出清零：%s", joined)
		require.Contains(t, joined, `"prompt_tokens":1000`)
		require.Contains(t, joined, `"total_tokens":1500`)
	})

	t.Run("cached_survives_missing_key", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertChatToGemini)
		_, _ = m.Map("", []byte(`{"candidates":[{"content":{"parts":[{"text":"a"}]},"index":0}],
			"usageMetadata":{"promptTokenCount":1000,"cachedContentTokenCount":800}}`))
		// 帧2 只有 prompt：cached 保持 800 ⇒ 客户端看到 gross prompt 1000 + cached 800。
		out, _ := m.Map("", []byte(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":1000}}`))
		joined := string(out) + string(m.Finish())
		require.Contains(t, joined, `"prompt_tokens":1000`, "gross 输入不折净额（客户端面口径）")
		require.Contains(t, joined, `"cached_tokens":800`, "缺失键保持已见命中（否则等于多收）：%s", joined)
	})

	t.Run("empty_usage_object_keeps_values", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertChatToGemini)
		_, _ = m.Map("", []byte(`{"candidates":[{"content":{"parts":[{"text":"a"}]},"index":0}],
			"usageMetadata":{"promptTokenCount":70,"candidatesTokenCount":30}}`))
		// 帧2：`usageMetadata` 是空对象（无任何键存在位）⇒ 一律保持。
		out, _ := m.Map("", []byte(`{"candidates":[{"finishReason":"STOP","index":0}],"usageMetadata":{}}`))
		joined := string(out) + string(m.Finish())
		require.Contains(t, joined, `"prompt_tokens":70`, "空 usageMetadata 不得清零：%s", joined)
		require.Contains(t, joined, `"completion_tokens":30`)
	})
}

// TestChatToGeminiRequestParallelToolResults I1：并行工具调用的 N 条 tool 结果
// 必须落在**同一个** user 轮（同一 turn 的多个 functionResponse part），不是 N 个
// 连续 user 轮。
func TestChatToGeminiRequestParallelToolResults(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","content":"","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},
			{"id":"c2","type":"function","function":{"name":"g","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"tool","tool_call_id":"c2","content":"r2"}]}`), domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)

	contents := gjson.GetBytes(out, "contents").Array()
	require.Len(t, contents, 3, "user / model / user（两条 tool 结果同一轮，不拆成 5 轮）")
	parts := contents[2].Get("parts").Array()
	require.Len(t, parts, 2, "同一 user 轮里的两个 functionResponse part")
	require.Equal(t, "user", contents[2].Get("role").String())
	require.Equal(t, "f", parts[0].Get("functionResponse.name").String())
	require.Equal(t, "r1", parts[0].Get("functionResponse.response.result").String())
	require.Equal(t, "g", parts[1].Get("functionResponse.name").String())

	// 被夹开的工具轮：user / assistant / tool ⇒ 仍是 3 轮（不因中断而多一轮空轮）。
	out2, err := ConvertRequest([]byte(`{"model":"m","messages":[
		{"role":"user","content":"q"},
		{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"r1"},
		{"role":"user","content":"next"}]}`), domain.ProtocolConvertChatToGemini)
	require.NoError(t, err)
	require.Len(t, gjson.GetBytes(out2, "contents").Array(), 4, "user / model / user(tool) / user")
}

// TestGeminiChatStreamMultiCandidate 多候选：候选 index 原样映射 choices[].index，
// 每个候选一个 part 帧、终态每个候选一帧。
func TestGeminiChatStreamMultiCandidate(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertChatToGemini)
	out, drop := m.Map("", []byte(`{"candidates":[
		{"content":{"parts":[{"text":"a"}]},"index":0},
		{"content":{"parts":[{"text":"b"}]},"index":1}]}`))
	require.False(t, drop)
	require.Contains(t, string(out), `"index":0`)
	require.Contains(t, string(out), `"index":1`)
}

// countOccurrences 计子串出现次数（测试断言用）。
func countOccurrences(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}

// hasSuffix 字符串后缀判定（本文件内联，避免为一个断言引 strings）。
func hasSuffix(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}

// TestGeminiSchemaWhitelistParity B4：schema 白名单有**两份**（方向不同），
// 它们的关系必须被钉住——否则一边加键、另一边静默漂移，线上表现为「同一份 schema
// 在两个方向被接受/拒绝不一致」。
//
//	出向 `geminiSchemaAllowed`（本文件方向的 chat/resp/mess → gemini）：20 键
//	入向 `schemaKeepKeys`（gemini → chat，`gemini_chat_req.go`）：16 键
//	差集 = 4 键（AI Studio 接受、但 T1 入向的 chat 目标不收）
func TestGeminiSchemaWhitelistParity(t *testing.T) {
	require.Len(t, geminiSchemaAllowed, 20, "出向白名单固定 20 键（字典序）")
	require.Len(t, schemaKeepKeys, 16, "入向白名单固定 16 键（T1 冻结）")

	// 出向 = 入向 ∪ 4 键（派生而非复制字面 ⇒ 这里能钉住关系）。
	for k := range schemaKeepKeys {
		require.Contains(t, geminiSchemaAllowed, k, "入向键 %q 必须也在出向白名单里", k)
	}
	diff := []string{}
	for _, k := range geminiSchemaAllowed {
		if !schemaKeepKeys[k] {
			diff = append(diff, k)
		}
	}
	require.Equal(t, geminiSchemaOutboundOnly, diff, "差集恰为这 4 键（顺序即字典序）")

	// 字典序（发射键序确定的前提）不得被派生逻辑破坏。
	for i := 1; i < len(geminiSchemaAllowed); i++ {
		require.Less(t, geminiSchemaAllowed[i-1], geminiSchemaAllowed[i])
	}
	// 下标表与白名单同源同序（单次遍历按下标复位发射序）。
	require.Len(t, geminiSchemaAllowedIdx, len(geminiSchemaAllowed))
	for i, k := range geminiSchemaAllowed {
		require.Equal(t, i, geminiSchemaAllowedIdx[k])
	}
	// 丢弃表：21 条已知键，计数键一律 `schema.<键>`（固定族键，不拼客户端字节）。
	require.Len(t, geminiSchemaDroppedFields, 21)
	for k, field := range geminiSchemaDroppedFields {
		require.Equal(t, "schema."+k, field)
	}
	// 两份白名单**不许相交**（同一个键不能既保留又计数）。
	for k := range geminiSchemaDroppedFields {
		require.NotContains(t, geminiSchemaAllowed, k)
	}
}
