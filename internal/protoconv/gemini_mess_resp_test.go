// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gemini_to_mess 非流式响应用例（spec gemini-to-mess §4.3 / §8 A6、A7）。
//
// 断言口径：12 型 content block **全覆盖**（未知型也必须计数，不许静默丢）；
// stop_reason 查表（**不经** chat 词表）；usage 必须 gross。

// convGeminiMessResponse 跑一次非流式响应转换。
func convGeminiMessResponse(t *testing.T, in string) []byte {
	t.Helper()
	out, err := ConvertResponse([]byte(in), geminiMessDir)
	require.NoError(t, err)
	require.True(t, json.Valid(out))
	return out
}

// messRespDropFields 本方向响应面计数的字段名集合（已排序）。
func messRespDropFields(t *testing.T) []string {
	t.Helper()
	prefix := string(geminiMessDir) + "|resp|"
	var fields []string
	for k := range DropCounts() {
		if strings.HasPrefix(k, prefix) {
			fields = append(fields, strings.TrimPrefix(k, prefix))
		}
	}
	sort.Strings(fields)
	return fields
}

// TestGeminiToMessResponseText 最小体：text → part、role=model、index=0、
// candidates 单元素信封。
func TestGeminiToMessResponseText(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessResponse(t, `{"id":"msg_1","type":"message","role":"assistant",
		"model":"claude-sonnet-4-5","content":[{"type":"text","text":"hi"}],
		"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":4}}`)
	require.Equal(t,
		`{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP",`+
			`"index":0}],"modelVersion":"claude-sonnet-4-5",`+
			`"usageMetadata":{"candidatesTokenCount":4,"promptTokenCount":10,"totalTokenCount":14}}`,
		string(out))
	require.Empty(t, messRespDropFields(t))
}

// TestGeminiToMessResponseThinking thinking → thought part（前缀序）+ 签名计数；
// redacted_thinking 计数丢弃。
func TestGeminiToMessResponseThinking(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessResponse(t, `{"model":"m","content":[
		{"type":"thinking","thinking":"plan","signature":"sig"},
		{"type":"text","text":"answer"}],"stop_reason":"end_turn"}`)
	require.Equal(t, "plan", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts.0.thought").Bool(),
		"思考 part 必须标 thought:true")
	require.Equal(t, "answer", gjson.GetBytes(out, "candidates.0.content.parts.1.text").String())
	require.Equal(t, "thoughtSignature", messRespDropFields(t)[0])

	ResetDropCounts()
	out = convGeminiMessResponse(t, `{"model":"m","content":[
		{"type":"redacted_thinking","data":"QUJD"},{"type":"text","text":"x"}]}`)
	require.Equal(t, []string{"redacted_thinking"}, messRespDropFields(t))
	require.Len(t, gjson.GetBytes(out, "candidates.0.content.parts").Array(), 1, "加密块不落 part")
}

// TestGeminiToMessResponseToolUse tool_use → functionCall{name,args}，id 计数
// （gemini 的 functionCall 没有 id）；非对象 input ⇒ {} + 计数。
func TestGeminiToMessResponseToolUse(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessResponse(t, `{"model":"m","content":[
		{"type":"text","text":"call"},
		{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"SF"}}],
		"stop_reason":"tool_use"}`)
	require.Equal(t, "get_weather", gjson.GetBytes(out, "candidates.0.content.parts.1.functionCall.name").String())
	require.Equal(t, "SF", gjson.GetBytes(out, "candidates.0.content.parts.1.functionCall.args.city").String())
	require.False(t, gjson.GetBytes(out, "candidates.0.content.parts.1.functionCall.id").Exists())
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String(),
		"tool_use 在 gemini 侧就是带 functionCall 的 STOP")
	require.Equal(t, []string{"tool_call_id"}, messRespDropFields(t))

	ResetDropCounts()
	out = convGeminiMessResponse(t, `{"model":"m","content":[
		{"type":"tool_use","name":"f","input":"scalar"}]}`)
	require.Equal(t, "{}", gjson.GetBytes(out, "candidates.0.content.parts.0.functionCall.args").Raw)
	require.Equal(t, []string{"tool_arguments_nonjson"}, messRespDropFields(t))
}

// TestGeminiToMessResponseServerToolFamily A6 的一半：8 个服务端工具块型 + 未知
// 块型**全部**落到同一个固定族键 `server_tool_use`（每型一条，不是每型一键）。
func TestGeminiToMessResponseServerToolFamily(t *testing.T) {
	types := []string{
		"server_tool_use",
		"web_search_tool_result",
		"web_fetch_tool_result",
		"code_execution_tool_result",
		"bash_code_execution_tool_result",
		"text_editor_code_execution_tool_result",
		"tool_search_tool_result",
		"container_upload",
		"some_future_block_type", // 未知型也不静默丢
	}
	for _, typ := range types {
		ResetDropCounts()
		out := convGeminiMessResponse(t, `{"model":"m","content":[
			{"type":"`+typ+`"},{"type":"text","text":"x"}]}`)
		require.Equal(t, []string{"server_tool_use"}, messRespDropFields(t), "块型：%s", typ)
		require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|server_tool_use"])
		require.Len(t, gjson.GetBytes(out, "candidates.0.content.parts").Array(), 1)
	}
	// 无 type 的块同样归族（不猜）。
	ResetDropCounts()
	convGeminiMessResponse(t, `{"model":"m","content":[{"text":"x"}]}`)
	require.Equal(t, []string{"server_tool_use"}, messRespDropFields(t))
}

// TestGeminiToMessResponseStopReasons stop_reason 七个官方值 + 未登记值的查表
// （A7：**不经** chat 词表，max_tokens 必须是 MAX_TOKENS 而不是 OTHER）。
func TestGeminiToMessResponseStopReasons(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"end_turn", "STOP"},
		{"stop_sequence", "STOP"},
		{"pause_turn", "STOP"},
		{"tool_use", "STOP"},
		{"max_tokens", "MAX_TOKENS"},
		{"model_context_window_exceeded", "MAX_TOKENS"},
		{"refusal", "SAFETY"},
		{"compaction", "OTHER"},
	} {
		ResetDropCounts()
		out := convGeminiMessResponse(t, `{"model":"m","content":[{"type":"text","text":"x"}],
			"stop_reason":"`+tc.reason+`"}`)
		require.Equal(t, tc.want, gjson.GetBytes(out, "candidates.0.finishReason").String(),
			"stop_reason=%s", tc.reason)
	}
	// 缺 stop_reason ⇒ 不写 finishReason（不冒充 STOP）。
	ResetDropCounts()
	out := convGeminiMessResponse(t, `{"model":"m","content":[{"type":"text","text":"x"}]}`)
	require.False(t, gjson.GetBytes(out, "candidates.0.finishReason").Exists())
}

// TestGeminiToMessResponseUsageGross A8：promptTokenCount 必须是 **gross**
// （net + cache_read + cache_creation）；cachedContentTokenCount 只在非 0 时写；
// 零用量不写 usageMetadata。
func TestGeminiToMessResponseUsageGross(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessResponse(t, `{"model":"m","content":[{"type":"text","text":"x"}],
		"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":30,
			"cache_creation_input_tokens":5}}`)
	require.Equal(t, float64(135), gjson.GetBytes(out, "usageMetadata.promptTokenCount").Float(),
		"gross = 100 + 30 + 5（mess 的 input_tokens 是净额）")
	require.Equal(t, float64(20), gjson.GetBytes(out, "usageMetadata.candidatesTokenCount").Float())
	require.Equal(t, float64(30), gjson.GetBytes(out, "usageMetadata.cachedContentTokenCount").Float())
	require.Equal(t, float64(155), gjson.GetBytes(out, "usageMetadata.totalTokenCount").Float())
	require.False(t, gjson.GetBytes(out, "usageMetadata.thoughtsTokenCount").Exists(),
		"不下发上游没有的口径")

	ResetDropCounts()
	out = convGeminiMessResponse(t, `{"model":"m","content":[{"type":"text","text":"x"}],
		"usage":{"input_tokens":10,"output_tokens":2}}`)
	require.False(t, gjson.GetBytes(out, "usageMetadata.cachedContentTokenCount").Exists(),
		"cache_read=0 不写该键")

	ResetDropCounts()
	out = convGeminiMessResponse(t, `{"model":"m","content":[{"type":"text","text":"x"}],
		"usage":{"input_tokens":0,"output_tokens":0}}`)
	require.False(t, gjson.GetBytes(out, "usageMetadata").Exists(), "零用量不写 usageMetadata")
}

// TestGeminiToMessResponseEmptyContent 空 content ⇒ 一个空 text part（不是
// `parts:[]`，也不是缺 content）。
func TestGeminiToMessResponseEmptyContent(t *testing.T) {
	ResetDropCounts()
	out := convGeminiMessResponse(t, `{"model":"m","content":[],"stop_reason":"end_turn"}`)
	require.Equal(t, "", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.Len(t, gjson.GetBytes(out, "candidates.0.content.parts").Array(), 1)
	require.Equal(t, "model", gjson.GetBytes(out, "candidates.0.content.role").String())
}
