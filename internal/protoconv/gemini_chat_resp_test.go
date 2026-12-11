// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// geminiResp 解码后的 Gemini 非流式响应视图（断言用；字段名即 wire 名）。
type geminiResp struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text         string `json:"text"`
				Thought      bool   `json:"thought"`
				FunctionCall *struct {
					Name string         `json:"name"`
					Args map[string]any `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
			Role string `json:"role"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
		Index        int64  `json:"index"`
	} `json:"candidates"`
	ModelVersion  string `json:"modelVersion"`
	UsageMetadata *struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		TotalTokenCount         int64 `json:"totalTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

// TestChatToGeminiResponseText A5 的响应面：文本 + finishReason + role=model +
// modelVersion 回填源。
func TestChatToGeminiResponseText(t *testing.T) {
	out, err := ConvertResponse([]byte(geminiContractFixtures()["resp_chat"]), geminiDir)
	require.NoError(t, err)
	var got geminiResp
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Candidates, 1)
	require.Equal(t, "model", got.Candidates[0].Content.Role)
	require.Len(t, got.Candidates[0].Content.Parts, 1)
	require.Equal(t, "hello", got.Candidates[0].Content.Parts[0].Text)
	require.Equal(t, "STOP", got.Candidates[0].FinishReason)
	require.Equal(t, int64(0), got.Candidates[0].Index)
	require.Equal(t, "gpt-4o", got.ModelVersion, "modelVersion = 上游 model（随后由 proxy 改写层换成客户端模型）")
}

// TestGeminiFinishReasonTable A9：chat finish_reason → Gemini finishReason 的
// 完整映射表（**未知值必须落 OTHER**——吞成 STOP 会让客户端把"上游给了个我们不
// 认识的原因"误读成正常结束，这是唯一有语义后果的分支）。
func TestGeminiFinishReasonTable(t *testing.T) {
	cases := []struct{ chat, want string }{
		{"stop", "STOP"},
		{"tool_calls", "STOP"},
		{"function_call", "STOP"},
		{"length", "MAX_TOKENS"},
		{"content_filter", "SAFETY"},
		{"", ""},                        // 增量帧没有 finishReason ⇒ 省略字段
		{"some_future_reason", "OTHER"}, // 未知 ⇒ OTHER
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, geminiFinishReason(tc.chat), "chat finish_reason %q", tc.chat)
	}
}

// TestChatToGeminiResponseUnknownFinishReason 端到端：未知 finish_reason 一路
// 落到响应的 `finishReason: "OTHER"`（表测试之外的接线证明）。
func TestChatToGeminiResponseUnknownFinishReason(t *testing.T) {
	body := []byte(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":"x"},"finish_reason":"some_future_reason"}]}`)
	out, err := ConvertResponse(body, geminiDir)
	require.NoError(t, err)
	require.Equal(t, "OTHER", gjson.GetBytes(out, "candidates.0.finishReason").String(),
		"未知 finish_reason 必须显式 OTHER：%s", out)
}

// TestChatToGeminiResponseUsage A11 的非流式口径：promptTokenCount 是 chat 的
// **gross** prompt_tokens（含缓存命中）、candidates = completion_tokens、
// cached = prompt_tokens_details.cached_tokens、total = prompt + candidates。
func TestChatToGeminiResponseUsage(t *testing.T) {
	out, err := ConvertResponse([]byte(geminiContractFixtures()["resp_chat"]), geminiDir)
	require.NoError(t, err)
	var got geminiResp
	require.NoError(t, json.Unmarshal(out, &got))
	require.NotNil(t, got.UsageMetadata)
	require.Equal(t, int64(10), got.UsageMetadata.PromptTokenCount, "gross（含缓存命中）：chat 的 prompt_tokens 即总额")
	require.Equal(t, int64(4), got.UsageMetadata.CandidatesTokenCount)
	require.Equal(t, int64(6), got.UsageMetadata.CachedContentTokenCount)
	require.Equal(t, int64(14), got.UsageMetadata.TotalTokenCount, "total = prompt + candidates，不透传上游 total_tokens")
	require.Zero(t, got.UsageMetadata.ThoughtsTokenCount, "thoughtsTokenCount 不下发")
}

// TestChatToGeminiResponseThoughtAndToolCalls reasoning_content → thought:true
// part；tool_calls → functionCall part（args 从 JSON 字符串解析成对象）。
func TestChatToGeminiResponseThoughtAndToolCalls(t *testing.T) {
	in := `{"choices":[{"finish_reason":"tool_calls","message":{
		"content":"let me check",
		"reasoning_content":"thinking...",
		"role":"assistant",
		"tool_calls":[{"function":{"arguments":"{\"city\":\"SH\"}","name":"get_weather"},"id":"call_9","type":"function"}]
	}}],"id":"c1","model":"upstream-model"}`
	ResetDropCounts()
	out, err := ConvertResponse([]byte(in), geminiDir)
	require.NoError(t, err)
	var got geminiResp
	require.NoError(t, json.Unmarshal(out, &got))
	parts := got.Candidates[0].Content.Parts
	require.Len(t, parts, 3)
	require.True(t, parts[0].Thought, "思考正文落 thought:true part")
	require.Equal(t, "thinking...", parts[0].Text)
	require.Equal(t, "let me check", parts[1].Text)
	require.NotNil(t, parts[2].FunctionCall)
	require.Equal(t, "get_weather", parts[2].FunctionCall.Name)
	require.Equal(t, "SH", parts[2].FunctionCall.Args["city"])
	require.Equal(t, "STOP", got.Candidates[0].FinishReason, "tool_calls 在 Gemini 侧是 STOP + functionCall part")
	require.Equal(t, int64(1), DropCounts()["gemini_to_chat|resp|tool_call_id"], "chat 的 tool id 在 Gemini 无载体：丢弃 + 计数")
}

// TestChatToGeminiResponseEmptyContentIsText 空应答仍给一个空 text part
// （`parts:[]` 与空串对客户端不是同一个语义）。
func TestChatToGeminiResponseEmptyContentIsText(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant"}}],"model":"m"}`), geminiDir)
	require.NoError(t, err)
	var got geminiResp
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Candidates[0].Content.Parts, 1)
	require.Equal(t, "", got.Candidates[0].Content.Parts[0].Text)
}

// TestChatToGeminiResponseDropsCarrierlessFields 响应面无载体字段必须计数
// （system_fingerprint / service_tier / logprobs / choices[1..]）。
func TestChatToGeminiResponseDropsCarrierlessFields(t *testing.T) {
	ResetDropCounts()
	in := `{"choices":[
		{"finish_reason":"stop","logprobs":{"x":1},"message":{"content":"a","role":"assistant"}},
		{"finish_reason":"stop","message":{"content":"b","role":"assistant"}}
	],"model":"m","service_tier":"default","system_fingerprint":"fp_1"}`
	out, err := ConvertResponse([]byte(in), geminiDir)
	require.NoError(t, err)
	var got geminiResp
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got.Candidates, 1, "多候选在 Gemini 回程只落一条")
	counts := DropCounts()
	require.Equal(t, int64(1), counts["gemini_to_chat|resp|system_fingerprint"])
	require.Equal(t, int64(1), counts["gemini_to_chat|resp|service_tier"])
	require.Equal(t, int64(1), counts["gemini_to_chat|resp|logprobs"])
	require.Equal(t, int64(1), counts["gemini_to_chat|resp|choices_nonzero"])
}

// TestChatToGeminiResponseFinishReasonMapping finish_reason 查表（MAX_TOKENS /
// SAFETY / STOP；未登记 → STOP）。
func TestChatToGeminiResponseFinishReasonMapping(t *testing.T) {
	for want, fr := range map[string]string{
		"MAX_TOKENS": "length", "SAFETY": "content_filter", "STOP": "tool_calls",
	} {
		out, err := ConvertResponse([]byte(`{"choices":[{"finish_reason":"`+fr+`","message":{"content":"x","role":"assistant"}}],"model":"m"}`), geminiDir)
		require.NoError(t, err)
		var got geminiResp
		require.NoError(t, json.Unmarshal(out, &got))
		require.Equal(t, want, got.Candidates[0].FinishReason, "finish_reason=%s", fr)
	}
}
