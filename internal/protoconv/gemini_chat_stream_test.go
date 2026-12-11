// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// geminiStreamFrames 把 mapper 的输出帧解码成断言视图（每帧一个
// GenerateContentResponse；`data:` 前缀与 JSON 数组分隔符由 proxy 的写出分支
// 决定，这里拿到的是**裸对象**）。
func geminiStreamFrames(t *testing.T, raw []string) []geminiResp {
	t.Helper()
	out := make([]geminiResp, 0, len(raw))
	for _, r := range raw {
		var f geminiResp
		require.NoError(t, json.Unmarshal([]byte(r), &f), "每帧必须是完整 GenerateContentResponse：%s", r)
		out = append(out, f)
	}
	return out
}

// TestGeminiStreamTextFrames A8 的主干：chat.completion.chunk → 逐帧
// GenerateContentResponse（content.parts[0].text），role=model 恒定，帧里没有
// `data:`/`event:`/`[DONE]`（编码是 proxy 的事）。
func TestGeminiStreamTextFrames(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	var frames []string
	for _, chunk := range []string{
		`{"choices":[{"delta":{"content":"he","role":"assistant"},"index":0}],"id":"c1","model":"up"}`,
		`{"choices":[{"delta":{"content":"llo"},"index":0}],"id":"c1","model":"up"}`,
	} {
		frame, dropped := m.Map("", []byte(chunk))
		require.False(t, dropped, "文本帧不丢")
		require.NotEmpty(t, frame)
		frames = append(frames, string(frame))
	}
	got := geminiStreamFrames(t, frames)
	require.Len(t, got, 2)
	require.Equal(t, "he", got[0].Candidates[0].Content.Parts[0].Text)
	require.Equal(t, "model", got[0].Candidates[0].Content.Role)
	require.Equal(t, "llo", got[1].Candidates[0].Content.Parts[0].Text)
	require.Equal(t, "up", got[0].ModelVersion, "modelVersion 随帧下发（proxy 改写层再换成客户端模型）")
}

// TestGeminiStreamDoneEmitsFinalUsage A11 的流式口径：`[DONE]` → 终止帧，
// usageMetadata 取 StreamMapper 的 **gross** it（含缓存命中）+ ot。
//
// 上游只发 prompt_tokens=10（其中 cached=6）：promptTokenCount 必须是 10，
// 不是 4——这里就是"净额少报"的回归锁。纯 usage 帧（choices 为空）不产帧、
// 只吸收，终态用量在终止帧一次给全。
func TestGeminiStreamDoneEmitsFinalUsage(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	_, dropped := m.Map("", []byte(`{"choices":[{"delta":{"content":"hi"},"index":0}],"id":"c1","model":"up"}`))
	require.False(t, dropped)
	_, dropped = m.Map("", []byte(`{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"c1","model":"up"}`))
	require.False(t, dropped, "finish_reason 帧照常下发（它不终止流）")
	frame, dropped := m.Map("", []byte(`{"choices":[],"id":"c1","model":"up","usage":{"completion_tokens":4,"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":6},"total_tokens":14}}`))
	require.True(t, dropped, "纯 usage 帧不产帧（终态在终止帧给全）")
	require.Nil(t, frame)
	frame, dropped = m.Map("", []byte("[DONE]"))
	require.False(t, dropped, "[DONE] 产出终止帧")
	var got geminiResp
	require.NoError(t, json.Unmarshal(frame, &got))
	require.Equal(t, "STOP", got.Candidates[0].FinishReason)
	require.NotNil(t, got.UsageMetadata)
	require.Equal(t, int64(10), got.UsageMetadata.PromptTokenCount, "gross：禁止用净额（10-6=4 是少报）")
	require.Equal(t, int64(4), got.UsageMetadata.CandidatesTokenCount)
	require.Equal(t, int64(6), got.UsageMetadata.CachedContentTokenCount)
	require.Equal(t, int64(14), got.UsageMetadata.TotalTokenCount)
}

// TestGeminiStreamToolCallsAccumulateToFinalFrame 工具调用分片：中间帧不产
// functionCall（Gemini 的 functionCall 必须完整），终止帧一次性给出；
// finishReason 为 STOP。
func TestGeminiStreamToolCallsAccumulateToFinalFrame(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	_, dropped := m.Map("", []byte(`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"","name":"get_weather"},"id":"call_1","index":0,"type":"function"}]},"index":0}],"id":"c1","model":"up"}`))
	require.True(t, dropped, "首片只带 name/id，无可下发内容")
	_, dropped = m.Map("", []byte(`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"city\":"},"index":0}]},"index":0}],"id":"c1","model":"up"}`))
	require.True(t, dropped, "参数分片同样不产帧")
	frame, dropped := m.Map("", []byte(`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"\"SH\"}"},"index":0}]},"finish_reason":"tool_calls","index":0}],"id":"c1","model":"up"}`))
	require.False(t, dropped, "finish_reason 帧照常下发")
	var mid geminiResp
	require.NoError(t, json.Unmarshal(frame, &mid))
	for _, p := range mid.Candidates[0].Content.Parts {
		require.Nil(t, p.FunctionCall, "中间帧不得出现残缺 functionCall")
	}
	frame, dropped = m.Map("", []byte("[DONE]"))
	require.False(t, dropped)
	var got geminiResp
	require.NoError(t, json.Unmarshal(frame, &got))
	parts := got.Candidates[0].Content.Parts
	require.Len(t, parts, 1)
	require.NotNil(t, parts[0].FunctionCall)
	require.Equal(t, "get_weather", parts[0].FunctionCall.Name)
	require.Equal(t, "SH", parts[0].FunctionCall.Args["city"], "分片 arguments 拼接后解析成对象")
	require.Equal(t, "STOP", got.Candidates[0].FinishReason)
}

// TestGeminiStreamFinishIdempotent Finish（正常 EOF）与 [DONE] 共用同一出口：
// 只产一次终止帧，之后到帧丢弃 + 计数。
func TestGeminiStreamFinishIdempotent(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	_, dropped := m.Map("", []byte(`{"choices":[{"delta":{"content":"x"},"index":0}],"id":"c1","model":"up"}`))
	require.False(t, dropped)
	first := m.Finish()
	require.NotEmpty(t, first, "EOF 终止帧必须产出")
	require.Nil(t, m.Finish(), "Finish 幂等：第二次不得重复终止帧")
	ResetDropCounts()
	frame, dropped := m.Map("", []byte(`{"choices":[{"delta":{"content":"late"},"index":0}],"id":"c1","model":"up"}`))
	require.True(t, dropped)
	require.Nil(t, frame)
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|resp|frame_after_terminal"])
}

// TestGeminiStreamFrameHasNoSSEEncoding 帧字节里不得出现 `data:`/`event:`/`[DONE]`
// ——编码（SSE 行 or JSON 数组）唯一由 proxy 的 gemini 写出分支决定（spec §5.4）。
func TestGeminiStreamFrameHasNoSSEEncoding(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	frame, _ := m.Map("", []byte(`{"choices":[{"delta":{"content":"x"},"index":0}],"id":"c1","model":"up"}`))
	s := string(frame)
	require.NotContains(t, s, "data:")
	require.NotContains(t, s, "event:")
	require.NotContains(t, s, "[DONE]")
	require.Equal(t, byte('{'), s[0], "帧是裸 JSON 对象")
}

// TestGeminiStreamErrorChunkDropped 流内 error 对象不在此处发明信封（proxy 的
// stream_exit gemini 分支是唯一出口）：丢弃 + 计数。
func TestGeminiStreamErrorChunkDropped(t *testing.T) {
	ResetDropCounts()
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	frame, dropped := m.Map("", []byte(`{"error":{"message":"boom","type":"upstream_error"}}`))
	require.True(t, dropped)
	require.Nil(t, frame)
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|resp|stream_error_chunk"])
}

// TestGeminiStreamThoughtDelta reasoning_content 分片 → thought:true part
// （客户端据此把思考与正文分桶）。
func TestGeminiStreamThoughtDelta(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	frame, _ := m.Map("", []byte(`{"choices":[{"delta":{"reasoning_content":"hmm"},"index":0}],"id":"c1","model":"up"}`))
	var got geminiResp
	require.NoError(t, json.Unmarshal(frame, &got))
	require.Len(t, got.Candidates[0].Content.Parts, 1)
	require.True(t, got.Candidates[0].Content.Parts[0].Thought)
	require.Equal(t, "hmm", got.Candidates[0].Content.Parts[0].Text)
}
