// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gemini_to_resp 非流式响应面用例（spec gemini-to-resp §4.4 / §8 A7）。
//
// 断言口径：`candidates[0]` 的 parts 顺序（thought → text → functionCall）、
// finishReason 四态、usageMetadata 双口径（prompt gross / total=prompt+candidates
// / 无 thoughts）、丢弃计数（call_id / refusal）。

// convGeminiRespResponse 跑一次响应转换。
func convGeminiRespResponse(t *testing.T, in string) []byte {
	t.Helper()
	out, err := ConvertResponse([]byte(in), geminiRespDir)
	require.NoError(t, err)
	return out
}

// respFaceDropFields 本次响应面计数的字段名集合（已排序）。
func respFaceDropFields(t *testing.T) []string {
	t.Helper()
	prefix := string(geminiRespDir) + "|resp|"
	var fields []string
	for k := range DropCounts() {
		if strings.HasPrefix(k, prefix) {
			fields = append(fields, strings.TrimPrefix(k, prefix))
		}
	}
	return fields
}

// TestGeminiToRespResponseCompleted completed：三类 output 投影 + usage 双口径 +
// modelVersion，且**不**下发 thoughtsTokenCount / resp 自有字段。
func TestGeminiToRespResponseCompleted(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespResponse(t, `{
		"id":"resp_1","model":"gpt-4o","status":"completed","object":"response",
		"output":[
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"think"}]},
			{"type":"message","role":"assistant","id":"msg_1","content":[
				{"type":"output_text","text":"hello","annotations":[]},
				{"type":"refusal","refusal":"no"}]},
			{"type":"function_call","id":"fc_1","call_id":"call_abc","name":"f","arguments":"{\"a\":1}"}],
		"usage":{"input_tokens":10,"output_tokens":4,"total_tokens":14,
			"input_tokens_details":{"cached_tokens":6}}}`)

	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts").IsArray())
	require.Equal(t, "think", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts.0.thought").Bool(), "reasoning → thought:true part")
	require.Equal(t, "hello", gjson.GetBytes(out, "candidates.0.content.parts.1.text").String())
	require.False(t, gjson.GetBytes(out, "candidates.0.content.parts.1.thought").Exists())
	require.Equal(t, "f", gjson.GetBytes(out, "candidates.0.content.parts.2.functionCall.name").String())
	require.Equal(t, float64(1), gjson.GetBytes(out, "candidates.0.content.parts.2.functionCall.args.a").Float())
	require.False(t, gjson.GetBytes(out, "candidates.0.content.parts.2.functionCall.id").Exists(),
		"call_id 在 gemini 无载体（不得写成 functionCall.id）")
	require.Equal(t, "model", gjson.GetBytes(out, "candidates.0.content.role").String())
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String())

	require.Equal(t, float64(10), gjson.GetBytes(out, "usageMetadata.promptTokenCount").Float(), "prompt = input_tokens（gross）")
	require.Equal(t, float64(4), gjson.GetBytes(out, "usageMetadata.candidatesTokenCount").Float())
	require.Equal(t, float64(14), gjson.GetBytes(out, "usageMetadata.totalTokenCount").Float(), "total = prompt + candidates")
	require.Equal(t, float64(6), gjson.GetBytes(out, "usageMetadata.cachedContentTokenCount").Float())
	require.False(t, gjson.GetBytes(out, "usageMetadata.thoughtsTokenCount").Exists())
	require.Equal(t, "gpt-4o", gjson.GetBytes(out, "modelVersion").String())

	require.False(t, gjson.GetBytes(out, "output").Exists(), "不得泄漏上游 output")
	require.False(t, gjson.GetBytes(out, "id").Exists(), "不得泄漏上游 id")
	require.ElementsMatch(t, []string{"call_id", "refusal"}, respFaceDropFields(t),
		"call_id 与 refusal 都要计数（gemini 无载体）")
	require.Equal(t, int64(1), DropCounts()[string(geminiRespDir)+"|resp|call_id"])
	require.Equal(t, int64(1), DropCounts()[string(geminiRespDir)+"|resp|refusal"])
}

// TestGeminiToRespResponseStatusIncomplete incomplete 四态：max_output_tokens →
// MAX_TOKENS、content_filter → SAFETY、其余/缺 reason → OTHER（**不经** chat 词表）。
func TestGeminiToRespResponseStatusIncomplete(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"max_output_tokens", "MAX_TOKENS"},
		{"content_filter", "SAFETY"},
		{"max_messages", "OTHER"},
		{"steered", "OTHER"},
		{"", "OTHER"},
	} {
		body := `{"status":"incomplete","usage":{"input_tokens":3,"output_tokens":2},
			"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"pa"}]}]`
		if tc.reason != "" {
			body += `,"incomplete_details":{"reason":"` + tc.reason + `"}`
		}
		body += `}`
		out := convGeminiRespResponse(t, body)
		require.Equal(t, tc.want, gjson.GetBytes(out, "candidates.0.finishReason").String(),
			"incomplete reason=%q", tc.reason)
		require.Equal(t, "pa", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String(),
			"截断也要下发已有内容（reason=%q）", tc.reason)
	}
}

// TestGeminiToRespResponseStatusFailed failed 是错误面：不得伪造成 STOP。
func TestGeminiToRespResponseStatusFailed(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"status":"failed","output":[]}`), geminiRespDir)
	require.ErrorIs(t, err, errResponsesFailed)
	require.Nil(t, out)
}

// TestGeminiToRespResponseNoUsage 零用量 ⇒ 不写 usageMetadata（0 值会被客户端
// 当「零消耗」展示，与 T1 同口径）。
func TestGeminiToRespResponseNoUsage(t *testing.T) {
	out := convGeminiRespResponse(t, `{"status":"completed","output":[],"usage":{"input_tokens":0,"output_tokens":0}}`)
	require.False(t, gjson.GetBytes(out, "usageMetadata").Exists())
	require.Equal(t, "", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String(),
		"空应答给一个空 text part（不写 parts:[]）")
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String())
}

// TestGeminiToRespResponseHostedToolItems 宿主工具 item 走 tool_item_<type> 归因
// （与 chat 目标同一张表），不进 message。
func TestGeminiToRespResponseHostedToolItems(t *testing.T) {
	ResetDropCounts()
	out := convGeminiRespResponse(t, `{"status":"completed","output":[
		{"type":"web_search_call","id":"ws_1"},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
	require.Equal(t, "done", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.Contains(t, respFaceDropFields(t), "tool_item_web_search_call")
}
