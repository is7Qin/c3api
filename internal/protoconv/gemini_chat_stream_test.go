// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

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
	require.True(t, dropped, "finish_reason 帧不产帧：finishReason/usage 只由终止帧出一次（P6 #3）")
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
	// finish_reason 帧本身不产帧（P6 #3：finishReason/usage 只由终止帧出一次）；
	// 工具参数分片已在上面被吸收。
	_, dropped = m.Map("", []byte(`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"\"SH\"}"},"index":0}]},"finish_reason":"tool_calls","index":0}],"id":"c1","model":"up"}`))
	require.True(t, dropped, "finish_reason 帧不产帧")
	frame, dropped := m.Map("", []byte("[DONE]"))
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

// TestGeminiStreamNoZeroUsageNoDoubleFinish P6 评审 #3：标准帧序
// （text → finish_reason → usage → [DONE]）下**不得**产出伪造的 0 用量帧，也不得
// 让 finishReason 出现两次。旧实现的坏帧序：
//
//	[…, {"finishReason":"STOP","usageMetadata":{0,0,0},"parts":[]},
//	     {"finishReason":"STOP","usageMetadata":{10,4,14}}]
func TestGeminiStreamNoZeroUsageNoDoubleFinish(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	var frames []string
	for _, chunk := range []string{
		`{"choices":[{"delta":{"content":"hi"},"index":0}],"id":"c1","model":"up"}`,
		`{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"c1","model":"up"}`,
		`{"choices":[],"usage":{"completion_tokens":4,"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":6},"total_tokens":14},"id":"c1","model":"up"}`,
		`[DONE]`,
	} {
		frame, dropped := m.Map("", []byte(chunk))
		if !dropped {
			frames = append(frames, string(frame))
		}
	}
	require.Len(t, frames, 2, "只有文本帧 + 终止帧：%v", frames)

	finishCount := 0
	for _, raw := range frames {
		require.False(t, gjson.Get(raw, "candidates.0.content.parts").IsArray() &&
			len(gjson.Get(raw, "candidates.0.content.parts").Array()) == 0,
			"任何帧都不得写空 parts 数组：%s", raw)
		if fr := gjson.Get(raw, "candidates.0.finishReason").String(); fr != "" {
			finishCount++
		}
		if gjson.Get(raw, "usageMetadata").Exists() {
			require.NotZero(t, gjson.Get(raw, "usageMetadata.totalTokenCount").Int(),
				"usageMetadata 只在 it+ot>0 时写（禁止伪造 0 用量）：%s", raw)
		}
		if parts := gjson.Get(raw, "candidates.0.content.parts"); parts.IsArray() {
			require.NotEmpty(t, parts.Array(), "content 只在与非空 parts 同现：%s", raw)
		}
	}
	require.Equal(t, 1, finishCount, "finishReason 只由终止帧出一次")

	last := frames[len(frames)-1]
	require.Equal(t, "STOP", gjson.Get(last, "candidates.0.finishReason").String())
	require.Equal(t, int64(14), gjson.Get(last, "usageMetadata.totalTokenCount").Int())
	require.False(t, gjson.Get(last, "candidates.0.content").Exists(),
		"无工具调用的终止帧不写 content（空 parts 不可渲染）：%s", last)
	// index 必须**存在**且为 0：只断言 `.Int()==0` 对「字段被删」也成立（P6b 评审 #4）。
	require.True(t, gjson.Get(last, "candidates.0.index").Exists(), "终止帧必须保留 index：%s", last)
	require.Equal(t, int64(0), gjson.Get(last, "candidates.0.index").Int())
}

// TestGeminiStreamZeroUsageStreamOmitsMetadata 上游全程零 token（如纯错误/心跳流）
// 时终止帧也不写 usageMetadata —— 0 值等于告诉客户端「零消耗」。
func TestGeminiStreamZeroUsageStreamOmitsMetadata(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	frame, dropped := m.Map("", []byte(`[DONE]`))
	require.False(t, dropped)
	require.NotNil(t, frame)
	require.False(t, gjson.GetBytes(frame, "usageMetadata").Exists(),
		"零用量不得写 usageMetadata：%s", frame)
	require.Equal(t, int64(0), gjson.GetBytes(frame, "candidates.0.index").Int())
	require.False(t, gjson.GetBytes(frame, "candidates.0.content").Exists())
	require.True(t, gjson.GetBytes(frame, "candidates.0.index").Exists(), "零用量终止帧也必须保留 index：%s", frame)
}

// TestGeminiStreamTerminalFinishReasonDefault A7（S3）：干净 EOF / `[DONE]` 而 chat
// 上游**没给** finish_reason（截断流、只有正文/用量帧、或客户端就在 `[DONE]` 结束）
// 时，终止帧仍必须带 `finishReason`，缺省是 **OTHER** —— 「上游没给原因」不是
// 「正常结束」，冒充 STOP 会让客户端把截断当成功（与 `gemini_to_resp` 的
// `geminiFinishFromIncomplete("")`、`gemini_to_mess` 的 `messStopToGeminiDefault`
// 同口径）。上游给了的照旧换算：STOP / MAX_TOKENS / SAFETY 一个都不许被覆盖。
func TestGeminiStreamTerminalFinishReasonDefault(t *testing.T) {
	const (
		textChunk  = `{"choices":[{"delta":{"content":"hi"},"index":0}],"id":"c1","model":"up"}`
		usageChunk = `{"choices":[],"usage":{"completion_tokens":4,"prompt_tokens":10,"total_tokens":14},"id":"c1","model":"up"}`
	)
	// run 跑完前缀帧（正文帧产帧、finish_reason/纯 usage 帧不产帧），返回已就绪的 mapper。
	run := func(t *testing.T, chunks ...string) *StreamMapper {
		t.Helper()
		m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
		for _, chunk := range chunks {
			frame, dropped := m.Map("", []byte(chunk))
			if strings.Contains(chunk, `"delta":{"content"`) {
				require.False(t, dropped, "正文帧必须产帧：%s", chunk)
				require.NotEmpty(t, frame)
				continue
			}
			require.True(t, dropped, "finish_reason/纯 usage 帧不产帧（终态只在终止帧出一次）：%s", chunk)
			require.Nil(t, frame)
		}
		return m
	}
	finishReasonOf := func(t *testing.T, frame []byte) string {
		t.Helper()
		require.NotEmpty(t, frame, "终止帧必须产出")
		var got geminiResp
		require.NoError(t, json.Unmarshal(frame, &got), "终止帧是完整 GenerateContentResponse：%s", frame)
		require.Len(t, got.Candidates, 1)
		return got.Candidates[0].FinishReason
	}

	// ① `[DONE]` 路径：上游只发了正文 + 用量，没有 finish_reason 帧。
	frame, dropped := run(t, textChunk, usageChunk).Map("", []byte("[DONE]"))
	require.False(t, dropped, "[DONE] 产出终止帧")
	require.Equal(t, "OTHER", finishReasonOf(t, frame), "[DONE] 缺省停因")

	// ② 干净 EOF 路径（sserelay.Config.Terminal）：同一个出口、同一个默认。
	require.Equal(t, "OTHER", finishReasonOf(t, run(t, textChunk, usageChunk).Finish()), "EOF 缺省停因")

	// ③ 空流 EOF：连正文都没有，终态仍要有原因（否则客户端只看到半截流）。
	require.Equal(t, "OTHER", finishReasonOf(t, run(t).Finish()), "空流 EOF 也必须有 finishReason")

	// ④ 上游给了的照旧换算——判据落在**换算后**的 fr 上：写成 `m.gemFinish == ""`
	// 会把合法 STOP 覆盖成 OTHER。
	stopChunk := `{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"c1","model":"up"}`
	frame, dropped = run(t, textChunk, stopChunk, usageChunk).Map("", []byte("[DONE]"))
	require.False(t, dropped)
	require.Equal(t, "STOP", finishReasonOf(t, frame), "上游 stop 不得被兜底覆盖")
	require.Equal(t, "MAX_TOKENS", finishReasonOf(t, run(t, textChunk,
		`{"choices":[{"delta":{},"finish_reason":"length","index":0}],"id":"c1","model":"up"}`,
		usageChunk).Finish()), "上游 length ⇒ MAX_TOKENS（chat 词表换算不变）")
	require.Equal(t, "SAFETY", finishReasonOf(t, run(t, textChunk,
		`{"choices":[{"delta":{},"finish_reason":"content_filter","index":0}],"id":"c1","model":"up"}`).Finish()),
		"上游 content_filter ⇒ SAFETY")
}
