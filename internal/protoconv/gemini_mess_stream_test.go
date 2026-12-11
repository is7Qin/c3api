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

// gemini_to_mess 流式映射用例（spec gemini-to-mess §4.4 / §8 A7、A8、A9）。
//
// 三条纪律：
//   - Mapper 只产**裸 JSON 对象**（不含 `data:` / `event:` / 数组分隔符）——两种
//     线上编码（`?alt=sse` 与 JSON 数组）由 proxy 的 geminiFrameWriter 承担，
//     同一份字节两边共用（两模式的用例在 internal/proxy/gemini_mess_test.go）；
//   - 每帧都 json.Valid 且单行；`finishReason` 恰好出现一次（终止帧唯一）；
//   - 分派按事件名（`switch m.dir` 的 case）；非规范上游（含仓库 fakeupstream）
//     只发 `data:` 行时，`Map` 先对 `name == ""` 做 `sserelay.InferEventName`
//     归一（推断不出则丢弃，绝不把裸字节透传进 gemini 的 JSON 数组）。

// newGeminiMessMapper 建一个本方向的 mapper。
func newGeminiMessMapper() *StreamMapper { return NewStreamMapper(geminiMessDir) }

// messStream 逐帧喂入并返回产物（drop 时返回 nil）。
func messStream(t *testing.T, m *StreamMapper, name, data string) []byte {
	t.Helper()
	out, _ := m.Map(name, []byte(data))
	if len(out) > 0 {
		require.True(t, json.Valid(out), "产物必须是合法 JSON：%s", out)
		require.False(t, hasWireEnvelope(out), "mapper 产物不得带 data:/event:/[DONE]：%s", out)
		require.NotContains(t, string(out), "\n", "每帧必须是单行完整对象")
	}
	return out
}

// messStreamFrames 喂一整个正常流（text + tool_use），返回全部产物。
func messStreamFrames(t *testing.T, m *StreamMapper) []string {
	t.Helper()
	seq := []struct{ name, data string }{
		{"message_start", `{"type":"message_start","message":{"id":"msg_1","model":"claude-x",
			"usage":{"input_tokens":100,"cache_read_input_tokens":30,"cache_creation_input_tokens":5,"output_tokens":1}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"he"}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"llo"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather"}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"SF\"}"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}
	var frames []string
	for _, e := range seq {
		if out := messStream(t, m, e.name, e.data); len(out) > 0 {
			frames = append(frames, string(out))
		}
	}
	return frames
}

// TestGeminiToMessStreamFrames 正常流：两个文本帧 + 一个终止帧；终止帧带
// finishReason、工具调用、gross usage，且**恰好一次**。
func TestGeminiToMessStreamFrames(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	frames := messStreamFrames(t, m)
	require.Len(t, frames, 3, "文本 delta 两帧 + 终止帧一帧（其余事件不产帧）")

	require.Equal(t, "he", gjson.Get(frames[0], "candidates.0.content.parts.0.text").String())
	require.Equal(t, "llo", gjson.Get(frames[1], "candidates.0.content.parts.0.text").String())
	require.Equal(t, "model", gjson.Get(frames[0], "candidates.0.content.role").String())
	require.Equal(t, "claude-x", gjson.Get(frames[0], "modelVersion").String())

	term := frames[2]
	require.Equal(t, "STOP", gjson.Get(term, "candidates.0.finishReason").String())
	require.Equal(t, "get_weather", gjson.Get(term, "candidates.0.content.parts.0.functionCall.name").String())
	require.Equal(t, "SF", gjson.Get(term, "candidates.0.content.parts.0.functionCall.args.city").String(),
		"input_json_delta 分片必须拼成完整 args 对象")
	require.Equal(t, float64(135), gjson.Get(term, "usageMetadata.promptTokenCount").Float(),
		"A8：promptTokenCount 是 gross（100 net + 30 + 5）")
	require.Equal(t, float64(42), gjson.Get(term, "usageMetadata.candidatesTokenCount").Float(),
		"output_tokens 来自 message_delta（message_start 里的 output_tokens 不用）")
	require.Equal(t, float64(30), gjson.Get(term, "usageMetadata.cachedContentTokenCount").Float())
	require.Equal(t, float64(177), gjson.Get(term, "usageMetadata.totalTokenCount").Float())
	require.Equal(t, 1, countFinishReason(frames), "finishReason 恰好一次")
	require.True(t, m.Done())
	require.Empty(t, m.Finish(), "已终态后 Finish 不得补假帧")
	// `tool_use.id` 在 gemini 的 functionCall 里没有载体 ⇒ 每个工具调用计一次
	// （与非流式 `messToolUseToGeminiPart` 同键同口径；P7 评审 Important：
	// 流式曾静默丢，同一响应两面 drops 对不上）。
	require.Equal(t, []string{"tool_call_id"}, messRespDropFields(t))
	require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|tool_call_id"])
}

// TestGeminiToMessStreamStopReason A7：stop_reason 查 messStopToGemini 表
// （**不写** m.stopReason——geminiChatFinish 的 chat 词表会把 max_tokens 掉成 OTHER）。
func TestGeminiToMessStreamStopReason(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"end_turn", "STOP"},
		{"tool_use", "STOP"},
		{"max_tokens", "MAX_TOKENS"},
		{"model_context_window_exceeded", "MAX_TOKENS"},
		{"refusal", "SAFETY"},
		{"compaction", "OTHER"},
	} {
		ResetDropCounts()
		m := newGeminiMessMapper()
		messStream(t, m, "message_delta",
			`{"type":"message_delta","delta":{"stop_reason":"`+tc.reason+`"},"usage":{"output_tokens":1}}`)
		term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
		require.Equal(t, tc.want, gjson.GetBytes(term, "candidates.0.finishReason").String(),
			"stop_reason=%s", tc.reason)
		require.True(t, m.Done())
	}
}

// TestGeminiToMessStreamUsageGrossOnce A8 的核心用例：message_delta 的累计 usage
// **不带** input_tokens 时，cache 分量不得被加第二次（message_start 已合成过
// gross）。这条用例是"m.it 净额化/gross 化写反"的变异靶。
func TestGeminiToMessStreamUsageGrossOnce(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "message_start", `{"type":"message_start","message":{"model":"m",
		"usage":{"input_tokens":100,"cache_read_input_tokens":30,"cache_creation_input_tokens":5,"output_tokens":1}}}`)
	messStream(t, m, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},
		"usage":{"output_tokens":7}}`)
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.Equal(t, float64(135), gjson.GetBytes(term, "usageMetadata.promptTokenCount").Float(),
		"累计帧不带 input_tokens ⇒ 仍是 135（不是 165，也不是 100）")

	// 带 input_tokens 的累计帧：以新净额为准，再合成 gross。
	ResetDropCounts()
	m = newGeminiMessMapper()
	messStream(t, m, "message_start", `{"type":"message_start","message":{"model":"m",
		"usage":{"input_tokens":100,"cache_read_input_tokens":30,"cache_creation_input_tokens":5}}}`)
	messStream(t, m, "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},
		"usage":{"input_tokens":200,"cache_read_input_tokens":50,"output_tokens":9}}`)
	term = messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.Equal(t, float64(255), gjson.GetBytes(term, "usageMetadata.promptTokenCount").Float(),
		"净额换成 200 + 50 + 5（cache_creation 沿用上一帧）= 255")
	require.Equal(t, float64(50), gjson.GetBytes(term, "usageMetadata.cachedContentTokenCount").Float())
}

// TestGeminiToMessStreamNoUsageZero 零用量流：终止帧不得写 usageMetadata。
func TestGeminiToMessStreamNoUsageZero(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "message_start", `{"type":"message_start","message":{"model":"m",
		"usage":{"input_tokens":0,"output_tokens":0}}}`)
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.False(t, gjson.GetBytes(term, "usageMetadata").Exists(), "0 值等于告诉客户端零消耗")
	require.Equal(t, "OTHER", gjson.GetBytes(term, "candidates.0.finishReason").String(),
		"没有 stop_reason ⇒ OTHER（不冒充 STOP）")
}

// TestGeminiToMessStreamThinkingAndSignature thinking_delta → thought part；
// signature_delta **不产帧**但计数（gemini 的响应面没有签名载体）。
func TestGeminiToMessStreamThinkingAndSignature(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`)
	f := messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`)
	require.Equal(t, "plan", gjson.GetBytes(f, "candidates.0.content.parts.0.text").String())
	require.True(t, gjson.GetBytes(f, "candidates.0.content.parts.0.thought").Bool())
	require.Empty(t, messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`),
		"签名不产帧")
	require.Equal(t, []string{"thoughtSignature"}, messRespDropFields(t))
}

// TestGeminiToMessStreamThoughtBitOnTextDelta content_block_start 里声明的
// thinking 块若把正文发成 text_delta（非规范上游），仍须标 thought:true
// ——"记 thought 位"的消费者。
func TestGeminiToMessStreamThoughtBitOnTextDelta(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"thinking"}}`)
	f := messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"thought-ish"}}`)
	require.True(t, gjson.GetBytes(f, "candidates.0.content.parts.0.thought").Bool())
	// 非 thinking 块的 text_delta 不标 thought。
	f = messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":"body"}}`)
	require.False(t, gjson.GetBytes(f, "candidates.0.content.parts.0.thought").Bool())
}

// TestGeminiToMessStreamRedactedCounted redacted_thinking：start 不产帧、stop 计数
// 一次（重复 stop 不重复计数）。
func TestGeminiToMessStreamRedactedCounted(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"QUJD"}}`)
	require.Empty(t, messRespDropFields(t), "start 时还不计数")
	require.Empty(t, messStream(t, m, "content_block_stop", `{"type":"content_block_stop","index":0}`))
	require.Equal(t, []string{"redacted_thinking"}, messRespDropFields(t))
	require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|redacted_thinking"])
	// 重复 stop（非规范上游）：不再计数。
	messStream(t, m, "content_block_stop", `{"type":"content_block_stop","index":0}`)
	require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|redacted_thinking"])
}

// TestGeminiToMessStreamCitationsCounted citations_delta 无载体 ⇒ 计数、不产帧。
func TestGeminiToMessStreamCitationsCounted(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	require.Empty(t, messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"url":"u"}}}`))
	require.Equal(t, []string{"citations"}, messRespDropFields(t))
}

// TestGeminiToMessStreamFrameAfterTerminal A9：终止帧之后的帧一律丢弃并计数
// （不许把已交付的终态写脏）。
func TestGeminiToMessStreamFrameAfterTerminal(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.True(t, m.Done())
	require.Empty(t, messStream(t, m, "message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":99}}`),
		"终态之后的帧必须丢弃")
	require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|frame_after_terminal"])
}

// TestGeminiToMessStreamErrorNoFakeSuccess 流内 error：计数 + 置 done，**不**发明
// 信封、Finish 不补成功终态。
func TestGeminiToMessStreamErrorNoFakeSuccess(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	require.Empty(t, messStream(t, m, "error",
		`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`))
	require.True(t, m.Done())
	require.Empty(t, m.Finish(), "错误之后不得补假成功终态")
	require.Equal(t, []string{"stream_error_chunk"}, messRespDropFields(t))
}

// TestGeminiToMessStreamFinishOnTruncation 上游截断（没有 message_stop 就 EOF）：
// Finish 补一次终态帧，finishReason 落 OTHER。
func TestGeminiToMessStreamFinishOnTruncation(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "message_start", `{"type":"message_start","message":{"model":"m",
		"usage":{"input_tokens":7,"output_tokens":1}}}`)
	messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`)
	require.False(t, m.Done())
	f := m.Finish()
	require.True(t, json.Valid(f))
	require.Equal(t, "OTHER", gjson.GetBytes(f, "candidates.0.finishReason").String())
	require.Equal(t, float64(7), gjson.GetBytes(f, "usageMetadata.promptTokenCount").Float())
	require.True(t, m.Done(), "补发后 Done 必须为真（sserelay 靠它保证恰好一次）")
}

// TestGeminiToMessStreamPingAndUnknownIgnored ping 与未知事件：不产帧、不计数、
// 不置 done（它们既不是内容也不是错误）。
func TestGeminiToMessStreamPingAndUnknownIgnored(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	for _, name := range []string{"ping", "content_block_delta_unknown"} {
		require.Empty(t, messStream(t, m, name, `{"type":"`+name+`"}`), name)
	}
	require.False(t, m.Done())
	require.Empty(t, messRespDropFields(t), "未知事件名不进计数键（键必须来自固定枚举）")
}

// TestGeminiToMessStreamMapDispatch 事件名来自 `event:` 行（`name != ""`）：
// 同一个 data 用不同事件名喂进去，落点必须按事件名判定——这条钉住
// "Map 里加的是具名分派、不是裸对象推断分支"。
func TestGeminiToMessStreamMapDispatch(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	// 同一份 data（合法 message_delta），给错事件名 ⇒ 不产帧也不改写终态。
	require.Empty(t, messStream(t, m, "content_block_delta",
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`))
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.Equal(t, "OTHER", gjson.GetBytes(term, "candidates.0.finishReason").String())
	require.False(t, gjson.GetBytes(term, "usageMetadata").Exists(), "错名事件不得污染 usage")
}

// TestGeminiToMessStreamDoneFrameDropped A8：`[DONE]` 这类**缺名且推断不出**
// 的帧（`data:` 前缀已由 relay 剥掉，此处是 relay 交进来的 data 体）必须
// `(nil, true)` 丢弃、不产帧。
//
// 为什么这条重要：gemini 客户端的帧是单个 JSON 对象，非 gemini 方向共用的
// "推断不出 ⇒ 裸字节透传"落到 gemini 的 JSON 数组里就是非法片段（`data: [DONE]`
// 混进 `[...]`）。本方向因此在 `name == ""` 处先归一、归一失败即丢。
func TestGeminiToMessStreamDoneFrameDropped(t *testing.T) {
	ResetDropCounts()
	for _, data := range []string{"[DONE]", "data: [DONE]", "not-json-at-all"} {
		m := newGeminiMessMapper()
		out, drop := m.Map("", []byte(data))
		require.True(t, drop, "data=%q 必须丢弃", data)
		require.Nil(t, out, "data=%q 不得产帧", data)
		require.False(t, m.Done(), "丢弃不等于终态")
	}
	require.Empty(t, messRespDropFields(t), "缺名且非终态：不计数（键只给已知事件）")
}

// TestGeminiToMessStreamDoneAfterTerminalCounted A8/§4.4：**终态之后**到达的
// 缺名帧仍要计 `frame_after_terminal`。
//
// 闸门放在 `name == ""` 归一之前才成立：否则 data-only 帧会在这里被静默丢掉，
// 线上与具名帧的口径不一致（具名帧走 `mapMessToGemini` 的 done 闸门，是计数的）。
func TestGeminiToMessStreamDoneAfterTerminalCounted(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.True(t, m.Done())

	out, drop := m.Map("", []byte("[DONE]"))
	require.True(t, drop)
	require.Nil(t, out)
	require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|frame_after_terminal"],
		"终态后的缺名帧必须计数（与具名帧同口径）")

	// 具名帧同口径，累加到同一个键。
	require.Empty(t, messStream(t, m, "message_delta",
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`))
	require.Equal(t, int64(2), DropCounts()[string(geminiMessDir)+"|resp|frame_after_terminal"])
}

// TestGeminiToMessStreamToolIDParityWithNonStream P7 评审 #1：**同一份**含 `id` 的
// tool_use 响应，走非流式与流式两条路径必须产出同一组 `drops` 键。
//
// 回归靶：流式的 `content_block_start/tool_use` 曾只收 `name`，`id` 静默丢弃不计数
// ——每次流式工具调用都会触发，且与非流式（`messToolUseToGeminiPart` 计
// `tool_call_id`）对不上。键属既有 31 集，A12 的分母不变。
func TestGeminiToMessStreamToolIDParityWithNonStream(t *testing.T) {
	const id = "toolu_parity_1"

	// 非流式：一个 tool_use 块（含 id + input）→ 计一次 tool_call_id。
	ResetDropCounts()
	out, err := ConvertResponse([]byte(`{"id":"msg_1","model":"claude-x","role":"assistant",
		"content":[{"type":"tool_use","id":"`+id+`","name":"get_weather","input":{"city":"SF"}}],
		"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":2}}`), geminiMessDir)
	require.NoError(t, err)
	nonStreamDrops := messRespDropFields(t)
	require.Equal(t, []string{"tool_call_id"}, nonStreamDrops)
	nonStreamArgs := gjson.GetBytes(out, "candidates.0.content.parts.0.functionCall.args").Raw

	// 流式：同样的块，args 走 input_json_delta 分片。
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "message_start", `{"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":10,"output_tokens":1}}}`)
	messStream(t, m, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"`+id+`","name":"get_weather","input":{}}}`)
	messStream(t, m, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"SF\"}"}}`)
	messStream(t, m, "content_block_stop", `{"type":"content_block_stop","index":0}`)
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.Equal(t, nonStreamDrops, messRespDropFields(t), "流式/非流式的 drops 键集合必须一致")
	require.Equal(t, nonStreamArgs, gjson.Get(string(term), "candidates.0.content.parts.0.functionCall.args").Raw,
		"两面的 args 也必须一致")
}

// TestGeminiToMessStreamToolInputAtStart P7 评审 #2：非规范但合法的上游可能把
// **全量 input** 放在 `content_block_start` 里（官方形态是空对象 + input_json_delta）。
// 不回落 ⇒ 终止帧 args 恒为 `{}` 且无计数，同一上游响应在两个端点上参数不同。
//
// 只认**非空对象**：`{}` 是官方 start 形态，不能因此压掉后续 delta（下一条用例钉）。
func TestGeminiToMessStreamToolInputAtStart(t *testing.T) {
	build := func(start string, deltas ...string) string {
		ResetDropCounts()
		m := newGeminiMessMapper()
		messStream(t, m, "content_block_start", start)
		for _, d := range deltas {
			messStream(t, m, "content_block_delta", d)
		}
		term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
		require.NotEmpty(t, term, "message_stop 必须产终止帧")
		require.Equal(t, []string{"tool_call_id"}, messRespDropFields(t), "fixture 带 id ⇒ 只计这一个键")
		return gjson.Get(string(term), "candidates.0.content.parts.0.functionCall.args").Raw
	}
	const head = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather",`
	// start 全量 input（无 delta）与 delta 累积两条路径必须等价。
	atStart := build(head + `"input":{"city":"SF"}}}`)
	byDelta := build(head+`"input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"SF\"}"}}`)
	require.JSONEq(t, byDelta, atStart, "start 全量 input 与 delta 累积的 args 必须一致")
	require.Equal(t, "SF", gjson.Get(atStart, "city").String())
}

// TestGeminiToMessStreamDeltaAfterAuthoritativeInput P7 复审 #1：start 已给全量
// input 之后仍来 `input_json_delta` 的非规范上游 ⇒ **不拼接**（否则把权威值拼坏）
// 且**计一次** `frame_after_terminal`（同族先例 `gemini_resp_stream.go` 的
// function_call_arguments.delta 就是这个口径；键属既有集，A12 分母不变）。
//
// 为什么必须钉：只写 `if !b.argsDone` 是静默丢弃——线上既看不出"权威值覆盖了
// 分片"，把条件改成无条件拼接也不会红。
func TestGeminiToMessStreamDeltaAfterAuthoritativeInput(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "content_block_start",
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"SF"}}}`)
	require.Empty(t, messStream(t, m, "content_block_delta",
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"zip\":\"94110\"}"}}`),
		"被覆盖的分片不得产帧")
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.JSONEq(t, `{"city":"SF"}`, gjson.Get(string(term), "candidates.0.content.parts.0.functionCall.args").Raw,
		"权威值必须原样保留（拼接会把 JSON 拼坏）")
	require.Equal(t, []string{"frame_after_terminal", "tool_call_id"}, messRespDropFields(t))
	require.Equal(t, int64(1), DropCounts()[string(geminiMessDir)+"|resp|frame_after_terminal"])
}

// TestGeminiToMessStreamEmptyInputAtStartKeepsDeltas 官方形态：start 的
// `input:{}` 是**占位**，正文仍走 input_json_delta ⇒ 不得被回落压掉。
func TestGeminiToMessStreamEmptyInputAtStartKeepsDeltas(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`)
	messStream(t, m, "content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"SF\"}"}}`)
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.Equal(t, "SF", gjson.Get(string(term), "candidates.0.content.parts.0.functionCall.args.city").String(),
		"空对象 start 之后的分片必须照常累积")
	require.Equal(t, []string{"tool_call_id"}, messRespDropFields(t))
}

// TestGeminiToMessStreamNonObjectInputAtStart start 的 `input` 非对象 ⇒ 计
// `tool_arguments_nonjson`（与非流式 `messToolUseToGeminiPart` 同口径）。
func TestGeminiToMessStreamNonObjectInputAtStart(t *testing.T) {
	ResetDropCounts()
	m := newGeminiMessMapper()
	messStream(t, m, "content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":"not-an-object"}}`)
	term := messStream(t, m, "message_stop", `{"type":"message_stop"}`)
	require.Equal(t, "{}", gjson.Get(string(term), "candidates.0.content.parts.0.functionCall.args").Raw)
	require.Equal(t, []string{"tool_arguments_nonjson", "tool_call_id"}, messRespDropFields(t))
}
