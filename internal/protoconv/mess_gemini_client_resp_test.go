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

// gemini 上游 → Anthropic Messages 客户端的**非流式响应面**
// （spec resp-mess-to-gemini §4.6.2 / A7）。

// TestGeminiStopToMessTable A7：逐 23 值断言 `geminiStopToMess`（不含工具调用）。
// 预言机用 `geminiFinishOracle`（与 resp 面同一份独立重写，两份表各自可证伪）。
func TestGeminiStopToMessTable(t *testing.T) {
	for _, o := range geminiFinishOracle {
		t.Run(o.gem, func(t *testing.T) {
			stop, drop := geminiStopToMess(o.gem, false)
			require.Equal(t, o.messStop, stop)
			require.Equal(t, o.drop, drop)
		})
	}
	// 有 functionCall ⇒ `tool_use` 优先（写 end_turn 会让客户端丢掉工具语义），
	// 但**计数在覆盖之前**（spec `backlog-behavior-fixes` S3）：drop 照表返回，
	// 调用方无条件计数。此前 hasToolCall 前置返回会把族计数整个吞掉。
	toolCallCases := []struct {
		gem  string
		drop string
	}{
		{"STOP", ""},
		{"MAX_TOKENS", ""},
		{"SAFETY", ""},
		{"MALFORMED_FUNCTION_CALL", geminiRespDropToolAnomaly},
		{"MISSING_THOUGHT_SIGNATURE", geminiRespDropDegraded},
		{"NO_SUCH_REASON", geminiRespDropFinishUnmapped},
		{"", ""}, // 空串：上游没给停因，不是"未知枚举"⇒ 不计数
	}
	for _, tc := range toolCallCases {
		stop, drop := geminiStopToMess(tc.gem, true)
		require.Equal(t, "tool_use", stop, "%q + 有工具调用 ⇒ tool_use", tc.gem)
		require.Equal(t, tc.drop, drop, "%q：覆盖可见值不得吞掉族计数", tc.gem)
	}
	// 未登记值 / 空值（上游没给 finishReason）。
	stop, drop := geminiStopToMess("NO_SUCH_REASON", false)
	require.Equal(t, "end_turn", stop)
	require.Equal(t, geminiRespDropFinishUnmapped, drop)
	stop, drop = geminiStopToMess("", false)
	require.Equal(t, "end_turn", stop)
	require.Empty(t, drop, "空 finishReason 不计数（截断流不等于未知枚举）")
}

// TestMessToGeminiResponseBlocks §4.6.2 的 content[] 三块：thinking / text /
// tool_use，顺序与上游 parts 一致；`tool_use.input` 是**对象**（mess 侧契约），
// id 用 `call_<n>`。
func TestMessToGeminiResponseBlocks(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[{"content":{"parts":[
		{"text":"think","thought":true},
		{"text":"hello"},
		{"functionCall":{"name":"f","args":{"a":1}}}
	],"role":"model"},"finishReason":"STOP","index":0}],
	"modelVersion":"gemini-2.5-pro","responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertMessToGemini)
	require.NoError(t, err)

	require.Equal(t, "msg_r1", gjson.GetBytes(out, "id").String())
	require.Equal(t, "message", gjson.GetBytes(out, "type").String())
	require.Equal(t, "assistant", gjson.GetBytes(out, "role").String())
	require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(out, "model").String())
	// gemini 不下发 stopSequence ⇒ 恒 null（不发明）。
	require.True(t, gjson.GetBytes(out, "stop_sequence").Type == gjson.Null)

	blocks := gjson.GetBytes(out, "content").Array()
	require.Len(t, blocks, 3)
	require.Equal(t, "thinking", blocks[0].Get("type").String())
	require.Equal(t, "think", blocks[0].Get("thinking").String())
	require.Equal(t, "text", blocks[1].Get("type").String())
	require.Equal(t, "hello", blocks[1].Get("text").String())
	require.Equal(t, "tool_use", blocks[2].Get("type").String())
	require.Equal(t, "call_0", blocks[2].Get("id").String())
	require.Equal(t, "f", blocks[2].Get("name").String())
	require.True(t, blocks[2].Get("input").IsObject(), "mess 的 tool_use.input 是对象（不是字符串）")
	require.Equal(t, int64(1), blocks[2].Get("input.a").Int())
	// stop_reason：有工具调用 ⇒ tool_use（不是 end_turn）。
	require.Equal(t, "tool_use", gjson.GetBytes(out, "stop_reason").String())
}

// TestMessToGeminiResponseUsage A7：usage 是 **net** 口径——input = gross − cached，
// cache_read 单列，output 含 thoughts，`cache_creation_input_tokens` 恒 0
// （gemini 无写缓存计量，但 mess 契约要求该字段存在）。
func TestMessToGeminiResponseUsage(t *testing.T) {
	in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"STOP","index":0}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,
		"cachedContentTokenCount":3,"totalTokenCount":16},"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertMessToGemini)
	require.NoError(t, err)
	require.Equal(t, int64(7), gjson.GetBytes(out, "usage.input_tokens").Int(), "net = gross - cached")
	require.Equal(t, int64(3), gjson.GetBytes(out, "usage.cache_read_input_tokens").Int())
	require.Equal(t, int64(0), gjson.GetBytes(out, "usage.cache_creation_input_tokens").Int())
	require.Equal(t, int64(6), gjson.GetBytes(out, "usage.output_tokens").Int(), "output 含 thoughts")
}

// TestMessToGeminiResponsePromptFeedback 0 候选 + `blockReason` ⇒ `stop_reason`
// 为 `refusal` + 计 `prompt_feedback_block`（不是空回答）。
func TestMessToGeminiResponsePromptFeedback(t *testing.T) {
	ResetDropCounts()
	out, err := ConvertResponse([]byte(`{"promptFeedback":{"blockReason":"SAFETY"},"responseId":"r1"}`),
		domain.ProtocolConvertMessToGemini)
	require.NoError(t, err)
	require.Equal(t, "refusal", gjson.GetBytes(out, "stop_reason").String())
	require.Len(t, gjson.GetBytes(out, "content").Array(), 0)
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertMessToGemini)+"|resp|prompt_feedback_block"])
}

// TestMessToGeminiResponseMultiCandidate 多候选只取 candidates[0] 并计
// `candidates_nonzero`。
func TestMessToGeminiResponseMultiCandidate(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[
		{"content":{"parts":[{"text":"first"}],"role":"model"},"finishReason":"STOP","index":0},
		{"content":{"parts":[{"text":"second"}],"role":"model"},"index":1}],"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertMessToGemini)
	require.NoError(t, err)
	require.Equal(t, "first", gjson.GetBytes(out, "content.0.text").String())
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertMessToGemini)+"|resp|candidates_nonzero"])
}

// TestMessToGeminiResponseToolAnomaly A7 的 `MALFORMED_FUNCTION_CALL` 计数格：
// 落 end_turn **并**计工具异常族（同时不得冒出一个 tool_use 块）。
func TestMessToGeminiResponseToolAnomaly(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"MALFORMED_FUNCTION_CALL","index":0}],"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertMessToGemini)
	require.NoError(t, err)
	require.Equal(t, "end_turn", gjson.GetBytes(out, "stop_reason").String())
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertMessToGemini)+"|resp|"+geminiRespDropToolAnomaly])
}

// TestMessToGeminiResponseNoMaxTokensFallback 缺 `responseId` 时 id 兜底
// `msg_gemini`（与 resp 面的 `resp_gemini` 同规则）。
func TestMessToGeminiResponseNoResponseID(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"STOP","index":0}]}`),
		domain.ProtocolConvertMessToGemini)
	require.NoError(t, err)
	require.Equal(t, "msg_gemini", gjson.GetBytes(out, "id").String())
}
