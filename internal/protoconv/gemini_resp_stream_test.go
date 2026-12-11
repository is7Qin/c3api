// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// gemini_to_resp 流式映射用例（spec gemini-to-resp §4.6 / §8 A8、A10）。
//
// 两条纪律：
//   - Mapper 只产**裸 JSON 对象**（不含 `data:` 行、不含 `event:` 行、不含数组
//     分隔符）——帧编码是 proxy 的 geminiFrameWriter 的事，两种模式共用同一份
//     字节（A8 的"两模式"在 proxy 侧用例里验，见 internal/proxy/gemini_resp_test.go）；
//   - 每个产物都必须 json.Valid，且 finishReason 恰好出现一次（终止帧唯一）。
func newGeminiRespMapper() *StreamMapper { return NewStreamMapper(geminiRespDir) }

// respStreamFrame 逐帧喂入（返回产物字节 + 是否终止帧）。
func respStreamFrame(t *testing.T, m *StreamMapper, data string) ([]byte, bool) {
	t.Helper()
	return m.Map(respEventName(data), []byte(data))
}

// respEventName `{"type":"x"}` → "x"（模拟 sserelay 的 event: 名）。
func respEventName(data string) string { return gjson.Get(data, "type").String() }

// TestGeminiRespStreamTextDeltas 文本增量 + 终止帧：每帧完整对象、无 event 行、
// finishReason 恰好一次、usage 只在终止帧、无 `[DONE]`。
func TestGeminiRespStreamTextDeltas(t *testing.T) {
	ResetDropCounts()
	m := newGeminiRespMapper()
	frames := []string{
		`{"type":"response.created","response":{"id":"r1","model":"gpt-4o","status":"in_progress"}}`,
		`{"type":"response.output_text.delta","delta":"he","output_index":0,"content_index":0}`,
		`{"type":"response.output_text.done","text":"hello","output_index":0,"content_index":0}`,
		`{"type":"response.completed","response":{"id":"r1","model":"gpt-4o","status":"completed",
			"usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":6}}}}`,
	}
	var got []string
	for _, f := range frames {
		out, _ := respStreamFrame(t, m, f)
		if len(out) == 0 {
			continue
		}
		require.False(t, hasWireEnvelope(out), "mapper 产物不得带 data:/event:/[DONE]：%s", out)
		require.True(t, json.Valid(out))
		require.NotContains(t, string(out), "\n", "每帧必须是单行完整对象")
		got = append(got, string(out))
	}
	require.Len(t, got, 2, "created/done 不产帧；delta 一帧 + 终止帧一帧")

	require.Equal(t, "he", gjson.Get(got[0], "candidates.0.content.parts.0.text").String())
	require.Equal(t, "model", gjson.Get(got[0], "candidates.0.content.role").String())
	require.Equal(t, "gpt-4o", gjson.Get(got[0], "modelVersion").String())

	term := got[1]
	require.Equal(t, "STOP", gjson.Get(term, "candidates.0.finishReason").String())
	require.Equal(t, float64(10), gjson.Get(term, "usageMetadata.promptTokenCount").Float(),
		"promptTokenCount 是 gross（input_tokens）")
	require.Equal(t, float64(4), gjson.Get(term, "usageMetadata.candidatesTokenCount").Float())
	require.Equal(t, float64(14), gjson.Get(term, "usageMetadata.totalTokenCount").Float())
	require.Equal(t, float64(6), gjson.Get(term, "usageMetadata.cachedContentTokenCount").Float())
	require.False(t, gjson.Get(term, "candidates.0.content").Exists(), "无工具调用时终止帧不写 content")
	require.Equal(t, 1, countFinishReason(got), "finishReason 恰好一次")
	require.True(t, m.Done())
	require.Empty(t, m.Finish(), "已终态后 Finish 不得补假帧")
}

// hasWireEnvelope 帧里是否混进了 wire 层标记（`data:` / `event:` / `[DONE]`）。
func hasWireEnvelope(b []byte) bool {
	s := string(b)
	return len(s) >= 5 && (s[:5] == "data:" || containsAny(s, "event:", "[DONE]"))
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(s) >= len(sub) {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}

// countFinishReason 统计产物里 finishReason 出现的帧数（不是出现次数）。
func countFinishReason(frames []string) int {
	n := 0
	for _, f := range frames {
		if gjson.Get(f, "candidates.0.finishReason").Exists() {
			n++
		}
	}
	return n
}

// TestGeminiRespStreamNoUsageZero 零用量流：终止帧不得写 usageMetadata（0 值等于
// 「本次调用零消耗」）。
func TestGeminiRespStreamNoUsageZero(t *testing.T) {
	m := newGeminiRespMapper()
	_, _ = respStreamFrame(t, m, `{"type":"response.output_text.delta","delta":"x"}`)
	out, drop := respStreamFrame(t, m, `{"type":"response.completed","response":{"status":"completed",
		"usage":{"input_tokens":0,"output_tokens":0}}}`)
	require.False(t, drop)
	require.False(t, gjson.GetBytes(out, "usageMetadata").Exists())
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String())
}

// TestGeminiRespStreamIncompleteFinish incomplete 的 finishReason 走 gemini 词汇
// （**不经** chat 词表：MAX_TOKENS 喂给 geminiFinishReason 会掉成 OTHER）。
func TestGeminiRespStreamIncompleteFinish(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"max_output_tokens", "MAX_TOKENS"},
		{"content_filter", "SAFETY"},
		{"weird", "OTHER"},
	} {
		m := newGeminiRespMapper()
		out, drop := respStreamFrame(t, m, `{"type":"response.incomplete","response":{"status":"incomplete",
			"incomplete_details":{"reason":"`+tc.reason+`"},
			"usage":{"input_tokens":2,"output_tokens":1}}}`)
		require.False(t, drop)
		require.Equal(t, tc.want, gjson.GetBytes(out, "candidates.0.finishReason").String(), "reason=%q", tc.reason)
		require.Equal(t, float64(3), gjson.GetBytes(out, "usageMetadata.totalTokenCount").Float())
	}
}

// TestGeminiRespStreamParallelToolOrder 并行工具按 output_index 排序（到达序
// 1,0 也必须输出 0,1），args 只有 deltas 时靠 done 兜底。
func TestGeminiRespStreamParallelToolOrder(t *testing.T) {
	ResetDropCounts()
	m := newGeminiRespMapper()
	for _, f := range []string{
		// 到达序：先是 output_index=1 的调用，再是 0。
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","name":"second"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"b\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"2}"}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"first"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"a\":1}"}`,
	} {
		out, _ := respStreamFrame(t, m, f)
		require.Empty(t, out, "工具分片不得单独出帧：%s", f)
	}
	term, drop := respStreamFrame(t, m, `{"type":"response.completed","response":{"status":"completed",
		"usage":{"input_tokens":1,"output_tokens":1}}}`)
	require.False(t, drop)
	require.Equal(t, "first", gjson.GetBytes(term, "candidates.0.content.parts.0.functionCall.name").String(),
		"parts 顺序必须按 output_index 升序")
	require.Equal(t, "second", gjson.GetBytes(term, "candidates.0.content.parts.1.functionCall.name").String())
	require.Equal(t, float64(1), gjson.GetBytes(term, "candidates.0.content.parts.0.functionCall.args.a").Float())
	require.Equal(t, float64(2), gjson.GetBytes(term, "candidates.0.content.parts.1.functionCall.args.b").Float(),
		"只有 deltas 时拼出的 args 必须可用")
}

// TestGeminiRespStreamArgsDoneAuthoritative arguments.done 是权威值：覆盖已拼的
// 分片；其后再来的 delta 不得把权威值拼坏。
func TestGeminiRespStreamArgsDoneAuthoritative(t *testing.T) {
	m := newGeminiRespMapper()
	for _, f := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"f"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"a\":"}`,
		`{"type":"response.function_call_arguments.done","output_index":0,"arguments":"{\"a\":9}"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"0}"}`,
	} {
		_, _ = respStreamFrame(t, m, f)
	}
	term, _ := respStreamFrame(t, m, `{"type":"response.completed","response":{"status":"completed"}}`)
	require.Equal(t, float64(9), gjson.GetBytes(term, "candidates.0.content.parts.0.functionCall.args.a").Float())
}

// TestGeminiRespStreamItemDoneFallback output_item.done 的完整 arguments 是兜底
// （分片缺失/被上游省略时）。
func TestGeminiRespStreamItemDoneFallback(t *testing.T) {
	m := newGeminiRespMapper()
	_, _ = respStreamFrame(t, m, `{"type":"response.output_item.added","output_index":0,
		"item":{"type":"function_call","name":"f"}}`)
	_, _ = respStreamFrame(t, m, `{"type":"response.output_item.done","output_index":0,
		"item":{"type":"function_call","name":"f","arguments":"{\"a\":5}"}}`)
	term, _ := respStreamFrame(t, m, `{"type":"response.completed","response":{"status":"completed"}}`)
	require.Equal(t, float64(5), gjson.GetBytes(term, "candidates.0.content.parts.0.functionCall.args.a").Float())
}

// TestGeminiRespStreamReasoningAndRefusal 思考增量 → thought:true；拒答增量走
// text 通道并计数（gemini 的 part 没有 refusal 载体）。
func TestGeminiRespStreamReasoningAndRefusal(t *testing.T) {
	ResetDropCounts()
	m := newGeminiRespMapper()
	out, _ := respStreamFrame(t, m, `{"type":"response.reasoning_summary_text.delta","delta":"think"}`)
	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts.0.thought").Bool())
	require.Equal(t, "think", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())

	out, _ = respStreamFrame(t, m, `{"type":"response.reasoning_text.delta","delta":"raw"}`)
	require.True(t, gjson.GetBytes(out, "candidates.0.content.parts.0.thought").Bool())

	out, _ = respStreamFrame(t, m, `{"type":"response.refusal.delta","delta":"no"}`)
	require.Equal(t, "no", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.Equal(t, int64(1), DropCounts()[string(geminiRespDir)+"|resp|refusal"])
}

// TestGeminiRespStreamFailedNoFakeTerminal response.failed 后不得补假成功终态：
// 不产帧、计数、置 done、Finish 也不补（A10）。
func TestGeminiRespStreamFailedNoFakeTerminal(t *testing.T) {
	ResetDropCounts()
	m := newGeminiRespMapper()
	_, _ = respStreamFrame(t, m, `{"type":"response.output_text.delta","delta":"par"}`)
	out, drop := respStreamFrame(t, m, `{"type":"response.failed","response":{"status":"failed",
		"error":{"code":"server_error","message":"boom"}}}`)
	require.True(t, drop, "错误帧不产产物（错误信封的唯一写出点是 proxy 的 geminiWriteStreamError）")
	require.Empty(t, out)
	require.True(t, m.Done())
	require.Empty(t, m.Finish(), "failed 之后不得补终态（不把失败伪装成成功）")
	require.Equal(t, int64(1), DropCounts()[string(geminiRespDir)+"|resp|stream_error_chunk"])
}

// TestGeminiRespStreamFinishOnEOF 上游正常 EOF 但没发终态事件（截断）：Finish 用
// 累计 usage 补一次终态，finishReason 缺省 OTHER（A10）。
func TestGeminiRespStreamFinishOnEOF(t *testing.T) {
	m := newGeminiRespMapper()
	out, _ := respStreamFrame(t, m, `{"type":"response.output_text.delta","delta":"x"}`)
	require.False(t, m.Done())
	require.NotEmpty(t, out)
	fin := m.Finish()
	require.NotEmpty(t, fin, "EOF 必须补终态帧")
	require.True(t, json.Valid(fin))
	require.Equal(t, "OTHER", gjson.GetBytes(fin, "candidates.0.finishReason").String())
	require.Empty(t, m.Finish(), "只补一次")
}

// TestGeminiRespStreamFrameAfterTerminal 终态后的帧丢弃并计数（不发第二份 usage）。
func TestGeminiRespStreamFrameAfterTerminal(t *testing.T) {
	ResetDropCounts()
	m := newGeminiRespMapper()
	_, _ = respStreamFrame(t, m, `{"type":"response.completed","response":{"status":"completed"}}`)
	_, drop := respStreamFrame(t, m, `{"type":"response.output_text.delta","delta":"late"}`)
	require.True(t, drop)
	require.Equal(t, int64(1), DropCounts()[string(geminiRespDir)+"|resp|frame_after_terminal"])
}

// TestGeminiRespStreamUnknownEventsDroppedSilently 未列举的事件静默丢弃（不计数）：
// 事件名由上游控制，拼进键会让包级计数表无界（P7b）。
func TestGeminiRespStreamUnknownEventsDroppedSilently(t *testing.T) {
	ResetDropCounts()
	m := newGeminiRespMapper()
	for _, typ := range []string{
		"response.content_part.added", "response.output_item.added",
		"response.output_text.done", "response.in_progress", "custom.whatever",
	} {
		out, drop := respStreamFrame(t, m, `{"type":"`+typ+`"}`)
		require.True(t, drop, "%s 不该产帧", typ)
		require.Empty(t, out)
	}
	require.Empty(t, dropKeySet(), "未知事件不得产生任何计数键")
}

// dropKeySet 当前包级计数键集合（流式用例断言"未知事件不产生任何键"）。
func dropKeySet() []string {
	var out []string
	for k := range DropCounts() {
		out = append(out, k)
	}
	return out
}

// TestGeminiRespStreamNonJSONFrame 非法帧静默丢弃（不 panic、不产帧）。
func TestGeminiRespStreamNonJSONFrame(t *testing.T) {
	m := newGeminiRespMapper()
	for _, f := range []string{"[DONE]", "", "{", "null"} {
		out, drop := m.Map("", []byte(f))
		require.True(t, drop, "%q 不该产帧", f)
		require.Empty(t, out)
	}
	require.False(t, m.Done(), "非法帧不得把流判成终态")
}

// TestGeminiRespChatSourceUnchanged T1 的 chat→gemini 流式路径不受本次改动影响：
// 同一组帧在 gemini_to_chat 下的产物与工具顺序（有序帧 = 到达序）不变。
func TestGeminiRespChatSourceUnchanged(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertGeminiToChat)
	_, _ = m.Map("", []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[
		{"index":0,"id":"c1","function":{"name":"f","arguments":"{\"a\":1}"}}]}}]}`))
	out, _ := m.Map("", []byte(`{"choices":[{"index":0,"delta":{"tool_calls":[
		{"index":1,"id":"c2","function":{"name":"g","arguments":"{}"}}]}}]}`))
	require.Empty(t, out)
	fin := m.Finish()
	require.Equal(t, "f", gjson.GetBytes(fin, "candidates.0.content.parts.0.functionCall.name").String())
	require.Equal(t, "g", gjson.GetBytes(fin, "candidates.0.content.parts.1.functionCall.name").String())
}

// BenchmarkGeminiChatFinish 终止帧的工具排序口径（P6 A#1/B#3）：并行调用 4 个时，
// `slices.SortStableFunc`（泛型比较器）对 `sort.SliceStable`（每帧反射构造
// swapper ⇒ +1~2 allocs）的差异在这里可观测。A17 的请求侧 bench 看不到本处
// （排序只发生在流式终止帧），故单独立一条。
func BenchmarkGeminiChatFinish(b *testing.B) {
	m := NewStreamMapper(geminiRespDir)
	for i := 3; i >= 0; i-- { // 乱序到达：强行让排序真的动元素
		for _, f := range []string{
			`{"type":"response.output_item.added","output_index":` + itoa(i) + `,"item":{"type":"function_call","name":"f` + itoa(i) + `"}}`,
			`{"type":"response.function_call_arguments.done","output_index":` + itoa(i) + `,"arguments":"{\"a\":1}"}`,
		} {
			// `output_item.added` 本就不产帧（只建槽），drop 与否与本次 bench 无关。
			_, _ = m.Map("", []byte(f))
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		m.done = false // 只测终止帧组装，不测去重
		_ = m.geminiChatFinish()
	}
}
