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

// gemini 上游 → Anthropic Messages 客户端的**流式面**
// （spec resp-mess-to-gemini §4.6.2 / A9、A18）。

func gemMessStreamGeminiMapper() *StreamMapper {
	return NewStreamMapper(domain.ProtocolConvertMessToGemini)
}

// TestMessToGeminiStreamEvents A9：帧序列——message_start 一次、块 start/delta/stop
// 严格顺序（不交叉）、`message_delta{usage}` + `message_stop` 恰好一次。
func TestMessToGeminiStreamEvents(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	var events []string
	for _, f := range []string{
		`{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro","responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"index":0}],"responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"a":1}}}],"role":"model"},"finishReason":"STOP","index":0}],"responseId":"r1"}`,
	} {
		out := gemStreamFrame(t, m, f)
		for _, data := range framesOf(t, out) {
			events = append(events, gjson.Get(data, "type").String())
		}
	}
	require.Equal(t, []string{
		"message_start",
		"content_block_start", // text 块
		"content_block_delta", // he
		"content_block_delta", // llo
		"content_block_stop",  // 切到工具块前先闭合 text
		"content_block_start", // tool_use 块
		"content_block_delta", // input_json_delta
		"content_block_stop",
		"message_delta",
		"message_stop",
	}, events, "块必须顺序闭合（start→delta*→stop 成对），终态由 finishReason 触发")
	require.Empty(t, m.Finish(), "已交付终态 ⇒ Finish 必须为空（恰好一次）")
	require.True(t, m.Done())
	require.Equal(t, "msg_r1", m.BindableID())
	require.Empty(t, DropCounts())
}

// TestMessToGeminiStreamStartUsageZero A9 的硬约束 1：`message_start.message.usage`
// 是 0（gemini 的 promptTokenCount 常只在末帧出现，首帧写终值等于谎报），
// 真值只在 `message_delta.usage`。
func TestMessToGeminiStreamStartUsageZero(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	first := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"cachedContentTokenCount":3},"responseId":"r1"}`)
	start := framesOf(t, first)[0]
	require.Equal(t, "message_start", gjson.Get(start, "type").String())
	require.Equal(t, int64(0), gjson.Get(start, "message.usage.input_tokens").Int(), "起始 usage 必须是 0")
	require.Equal(t, int64(0), gjson.Get(start, "message.usage.output_tokens").Int())

	term := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"text":"y"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"cachedContentTokenCount":3,"totalTokenCount":16},"responseId":"r1"}`)
	data := framesOf(t, term)
	md := data[len(data)-2]
	require.Equal(t, "message_delta", gjson.Get(md, "type").String())
	require.Equal(t, int64(7), gjson.Get(md, "usage.input_tokens").Int(), "终值 net（gross − cached）")
	require.Equal(t, int64(3), gjson.Get(md, "usage.cache_read_input_tokens").Int())
	require.Equal(t, int64(0), gjson.Get(md, "usage.cache_creation_input_tokens").Int())
	require.Equal(t, int64(6), gjson.Get(md, "usage.output_tokens").Int(), "输出含 thoughts")
	require.Equal(t, "message_stop", gjson.Get(data[len(data)-1], "type").String())
}

// TestMessToGeminiStreamThinking 思考块：独立 index、有自己的 start/stop（Anthropic
// 的 thinking 块不能混进 text 块），且**不写** signature_delta（gemini 没有签名通道，
// 凭空造会让客户端回传被拒）。
func TestMessToGeminiStreamThinking(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	out := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"text":"ponder","thought":true},{"text":"answer"}],"role":"model"},"index":0}],"responseId":"r1"}`)
	data := framesOf(t, out)
	var kinds []string
	for _, d := range data {
		switch gjson.Get(d, "type").String() {
		case "content_block_start":
			kinds = append(kinds, gjson.Get(d, "content_block.type").String())
		}
	}
	require.Equal(t, []string{"thinking", "text"}, kinds, "思考与正文各占一块")
	require.NotContains(t, string(out), "signature_delta", "gemini 没有签名通道")
	// 有序块：thinking 块在 text 块 start 之前已 stop（data[0] 是 message_start）。
	require.Equal(t, "content_block_delta", gjson.Get(data[2], "type").String())
	require.Equal(t, "content_block_stop", gjson.Get(data[3], "type").String())
	require.Equal(t, int64(0), gjson.Get(data[3], "index").Int())
	require.Equal(t, "content_block_start", gjson.Get(data[4], "type").String())
	require.Equal(t, int64(1), gjson.Get(data[4], "index").Int())
}

// TestMessToGeminiStreamToolUseID 工具块 id 由唯一分配器给（`call_<n>`），与非流式
// 同源；`input` 以 `{}` 起手、参数走 `input_json_delta`。
func TestMessToGeminiStreamToolUseID(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	out := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"a":1}}},{"functionCall":{"name":"g","args":{}}}],"role":"model"},"finishReason":"STOP","index":0}],"responseId":"r1"}`)
	data := framesOf(t, out)
	var starts []string
	for _, d := range data {
		if gjson.Get(d, "type").String() == "content_block_start" &&
			gjson.Get(d, "content_block.type").String() == "tool_use" {
			starts = append(starts, gjson.Get(d, "content_block.id").String())
			require.True(t, gjson.Get(d, "content_block.input").IsObject(), "input 必须是对象")
		}
	}
	require.Equal(t, []string{"call_0", "call_1"}, starts, "每个 functionCall 各占一块，id 单调")
	require.Equal(t, "tool_use", gjson.Get(data[len(data)-2], "delta.stop_reason").String(),
		"有工具调用 ⇒ stop_reason=tool_use")
}

// TestMessToGeminiStreamStopTable A9/A7 交叉：23 值停因表在流式面同样生效
// （非流式由 TestGeminiStopToMessTable 覆盖，这里钉「流式走同一张表」）。
func TestMessToGeminiStreamStopTable(t *testing.T) {
	for _, o := range geminiFinishOracle {
		t.Run(o.gem, func(t *testing.T) {
			ResetDropCounts()
			m := gemMessStreamGeminiMapper()
			out := gemStreamFrame(t, m,
				`{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"`+o.gem+`","index":0}],"responseId":"r1"}`)
			data := framesOf(t, out)
			md := data[len(data)-2]
			require.Equal(t, "message_delta", gjson.Get(md, "type").String())
			require.Equal(t, o.messStop, gjson.Get(md, "delta.stop_reason").String())
			require.Equal(t, gjson.Null, gjson.Get(md, "delta.stop_sequence").Type, "gemini 不下发 stopSequence ⇒ 恒 null")
			if o.drop == "" {
				require.Empty(t, DropCounts(), "%q：不该计数", o.gem)
			} else {
				require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertMessToGemini)+"|resp|"+o.drop])
			}
		})
	}
}

// TestMessToGeminiStreamPromptFeedback 0 候选 + `blockReason` ⇒ `refusal` 终态 +
// 计 `prompt_feedback_block`（content 为空）。
func TestMessToGeminiStreamPromptFeedback(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	out := gemStreamFrame(t, m, `{"promptFeedback":{"blockReason":"SAFETY"},"responseId":"r1"}`)
	data := framesOf(t, out)
	require.Equal(t, "message_start", gjson.Get(data[0], "type").String())
	md := data[len(data)-2]
	require.Equal(t, "refusal", gjson.Get(md, "delta.stop_reason").String())
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertMessToGemini)+"|resp|prompt_feedback_block"])
}

// TestMessToGeminiStreamNoFinishEOF A9/A18：内容帧后直接 EOF（上游截断）⇒
// `Finish()` 补 `message_delta` + `message_stop` 一次（缺了客户端只看到半截流）。
func TestMessToGeminiStreamNoFinishEOF(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	gemStreamFrame(t, m, `{"candidates":[{"content":{"parts":[{"text":"half"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2},"responseId":"r1"}`)
	fin := m.Finish()
	require.NotEmpty(t, fin, "缺 finishReason 时 EOF 必须补终态")
	data := framesOf(t, fin)
	require.Equal(t, "content_block_stop", gjson.Get(data[0], "type").String(), "先闭合未闭合块")
	require.Equal(t, "message_delta", gjson.Get(data[1], "type").String())
	require.Equal(t, "end_turn", gjson.Get(data[1], "delta.stop_reason").String())
	require.Equal(t, int64(5), gjson.Get(data[1], "usage.input_tokens").Int())
	require.Equal(t, "message_stop", gjson.Get(data[2], "type").String())
	require.Empty(t, m.Finish(), "第二次 Finish 必须为空")
}

// TestMessToGeminiStreamError 上游错误帧 ⇒ mess `error` 事件（固定文案 + 上游
// status 作 type，不透传原文），其后帧计 `frame_after_terminal`。
func TestMessToGeminiStreamError(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	out := gemStreamFrame(t, m, `{"error":{"code":429,"message":"key AIza-SECRET","status":"RESOURCE_EXHAUSTED"}}`)
	require.Contains(t, string(out), `"type":"error"`)
	require.Contains(t, string(out), "RESOURCE_EXHAUSTED")
	require.NotContains(t, string(out), "AIza-SECRET", "上游原文不得透给客户端")
	require.True(t, m.Done())
	out2, drop := m.Map("message", []byte(`{"candidates":[{"content":{"parts":[{"text":"late"}]},"index":0}]}`))
	require.Nil(t, out2)
	require.True(t, drop)
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertMessToGemini)+"|resp|frame_after_terminal"])
}

// TestMessToGeminiStreamMultipleChunksSameBlock 同一 kind 的多片共用一个块（不重复
// 发 start、不重复 stop），index 不增。
func TestMessToGeminiStreamMultipleChunksSameBlock(t *testing.T) {
	ResetDropCounts()
	m := gemMessStreamGeminiMapper()
	var starts int
	for _, f := range []string{
		`{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0}],"responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"b"}],"role":"model"},"index":0}],"responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"c"}],"role":"model"},"index":0}],"responseId":"r1"}`,
	} {
		for _, d := range framesOf(t, gemStreamFrame(t, m, f)) {
			if gjson.Get(d, "type").String() == "content_block_start" {
				starts++
			}
		}
	}
	require.Equal(t, 1, starts, "同 kind 续用同一块")
	fin := m.Finish()
	data := framesOf(t, fin)
	var stops int
	for _, d := range data {
		if gjson.Get(d, "type").String() == "content_block_stop" {
			stops++
		}
	}
	require.Equal(t, 1, stops, "块只关闭一次")
}
