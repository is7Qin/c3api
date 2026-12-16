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

// gemini 上游 → resp 客户端的**流式面**（spec resp-mess-to-gemini §4.6.1 / A8、A18）。

// gemRespStreamGeminiMapper 本方向 mapper（`Map` 必须走 gemini 源前置分派）。
func gemRespStreamGeminiMapper() *StreamMapper {
	return NewStreamMapper(domain.ProtocolConvertRespToGemini)
}

// gemStreamFrame 逐帧喂入并断帧纪律：产物只含 EventSource 帧（`event:`/`data:`
// 行，每帧以空行结尾）、每帧 `data:` 都是合法 JSON、不含 `[DONE]`。
func gemStreamFrame(t *testing.T, m *StreamMapper, data string) []byte {
	t.Helper()
	out, drop := m.Map("message", []byte(data))
	if len(out) == 0 {
		return nil
	}
	require.False(t, drop, "有产物就不是丢弃帧")
	for _, line := range framesOf(t, out) {
		require.True(t, json.Valid([]byte(line)), "data 行必须是合法 JSON：%s", line)
		require.NotEqual(t, "[DONE]", line, "gemini 上游没有 [DONE] 语义")
	}
	return out
}

// framesOf 拆出产物里每条 `data: ` 行的 JSON（顺带断言帧结构：只有 event:/data:
// 行，且最后一帧以空行收尾）。
func framesOf(t *testing.T, out []byte) []string {
	t.Helper()
	var (
		lines  []string
		cur    string
		frames int
	)
	for _, raw := range splitLines(out) {
		switch {
		case raw == "":
			frames++
			lines = append(lines, cur)
			cur = ""
		case len(raw) > 7 && raw[:7] == "event: ":
		case len(raw) > 6 && raw[:6] == "data: ":
			if cur != "" {
				t.Fatalf("一帧里出现两条 data 行（转换层不该合并多帧）：%q", out)
			}
			cur = raw[6:]
		default:
			t.Fatalf("非 EventSource 行：%q（产物：%q）", raw, out)
		}
	}
	require.Equal(t, 0, len(cur), "产物必须以空行收尾：%q", out)
	require.Equal(t, frames, len(lines))
	return lines
}

// splitLines 按 `\n` 切行并去掉行尾 `\r`。
func splitLines(b []byte) []string {
	var out []string
	start := 0
	for i := 0; i < len(b); i++ {
		if b[i] != '\n' {
			continue
		}
		line := string(b[start:i])
		if n := len(line); n > 0 && line[n-1] == '\r' {
			line = line[:n-1]
		}
		out = append(out, line)
		start = i + 1
	}
	if start < len(b) {
		out = append(out, string(b[start:]))
	}
	return out
}

// TestRespToGeminiStreamEvents A8：帧序列与形状——created 一次、item 生命周期成对、
// 终止帧恰好一次（`response.completed` 且 usage 只在终态）。
func TestRespToGeminiStreamEvents(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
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
		"response.created",
		"response.output_item.added", // message（首片文本）
		"response.output_text.delta", // he
		"response.output_text.delta", // llo
		"response.output_item.added", // function_call
		"response.function_call_arguments.delta",
		"response.output_item.done", // message
		"response.output_item.done", // function_call
		"response.completed",
	}, events, "终态由 finishReason 触发；Finish() 不再补第二份")
	require.Empty(t, m.Finish(), "已交付终态 ⇒ Finish 必须为空（恰好一次）")
	require.True(t, m.Done())
	require.Equal(t, "resp_r1", m.BindableID(), "可续接 id 与帧内 response.id 同源")
	require.Empty(t, DropCounts(), "正常 STOP 流不计数")
}

// TestRespToGeminiStreamUsageOnlyAtTerminal A8：usage 只在终止帧出现，且是
// gross input + output 含 thoughts（与非流式同口径）。
func TestRespToGeminiStreamUsageOnlyAtTerminal(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
	first := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4},"responseId":"r1"}`)
	// `response.created` 的 `usage` 显式为 null（还没有用量可报）；中间帧不得出现
	// 任何 usage 数值 ⇒ 只有终止帧承载 usage。
	for _, data := range framesOf(t, first) {
		require.True(t, gjson.Get(data, "response.usage").Type == gjson.Null,
			"中间帧的 usage 必须为空：%s", data)
		require.False(t, gjson.Get(data, "response.usage.output_tokens").Exists())
	}
	term := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"text":"y"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"cachedContentTokenCount":3,"totalTokenCount":16},"responseId":"r1"}`)
	data := framesOf(t, term)
	require.Equal(t, "response.completed", gjson.Get(data[len(data)-1], "type").String())
	require.Equal(t, int64(10), gjson.Get(data[len(data)-1], "response.usage.input_tokens").Int())
	require.Equal(t, int64(6), gjson.Get(data[len(data)-1], "response.usage.output_tokens").Int())
	require.Equal(t, int64(2), gjson.Get(data[len(data)-1], "response.usage.output_tokens_details.reasoning_tokens").Int())
	require.Equal(t, int64(3), gjson.Get(data[len(data)-1], "response.usage.input_tokens_details.cached_tokens").Int())
	require.Equal(t, int64(16), gjson.Get(data[len(data)-1], "response.usage.total_tokens").Int())
}

func TestRespToGeminiStreamSplitUsage(t *testing.T) {
	const both = `"candidatesTokenCount":4,"thoughtsTokenCount":20`
	for _, tc := range []struct {
		name, first, last string
		output, thoughts  int64
	}{
		{"thoughts_first", `"thoughtsTokenCount":20`, `"candidatesTokenCount":4`, 24, 20},
		{"candidates_first", `"candidatesTokenCount":4`, `"thoughtsTokenCount":20`, 24, 20},
		{"candidates_updated", both, `"candidatesTokenCount":6`, 26, 20},
		{"reset_candidates", both, `"candidatesTokenCount":0`, 20, 20},
		{"reset_thoughts", both, `"thoughtsTokenCount":0`, 4, 0},
		{"no_update", both, "", 24, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := gemRespStreamGeminiMapper()
			gemStreamFrame(t, m, `{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":7,`+tc.first+`}}`)
			frames := framesOf(t, gemStreamFrame(t, m, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{`+tc.last+`}}`))
			require.NotEmpty(t, frames)
			last := gjson.Parse(frames[len(frames)-1])
			require.Equal(t, "response.completed", last.Get("type").String())
			u := last.Get("response.usage")
			require.EqualValues(t, 100, u.Get("input_tokens").Int())
			require.EqualValues(t, 7, u.Get("input_tokens_details.cached_tokens").Int())
			require.Equal(t, tc.output, u.Get("output_tokens").Int())
			require.Equal(t, tc.thoughts, u.Get("output_tokens_details.reasoning_tokens").Int())
			require.Equal(t, 100+tc.output, u.Get("total_tokens").Int())
		})
	}
}

// TestRespToGeminiStreamThinking 思考片 → reasoning item + summary_text delta
// （gemini 的 `thought:true` 是**纯文本**思考，没有加密签名通道）。
func TestRespToGeminiStreamThinking(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
	out := gemStreamFrame(t, m,
		`{"candidates":[{"content":{"parts":[{"text":"ponder","thought":true}],"role":"model"},"index":0}],"responseId":"r1"}`)
	data := framesOf(t, out)
	require.Equal(t, "response.created", gjson.Get(data[0], "type").String())
	require.Equal(t, "response.output_item.added", gjson.Get(data[1], "type").String())
	require.Equal(t, "reasoning", gjson.Get(data[1], "item.type").String())
	require.Equal(t, "response.reasoning_summary_text.delta", gjson.Get(data[2], "type").String())
	require.Equal(t, "ponder", gjson.Get(data[2], "delta").String())
	require.True(t, gjson.Get(data[2], "item_id").Exists(), "delta 必须带 item_id")
	require.Equal(t, "rs_r1_0", gjson.Get(data[2], "item_id").String(), "delta 的 item_id 与 added 的 item.id 同源")
}

// TestRespToGeminiStreamNoFinishEOF A8/A18：上游只给内容帧就 EOF（无 finishReason）
// ⇒ `Finish()` 补一次终态（completed + 不计数：截断流不等于未知枚举）。
func TestRespToGeminiStreamNoFinishEOF(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
	gemStreamFrame(t, m, `{"candidates":[{"content":{"parts":[{"text":"half"}],"role":"model"},"index":0}],"responseId":"r1"}`)
	fin := m.Finish()
	require.NotEmpty(t, fin, "缺 finishReason 时 EOF 必须补终态")
	data := framesOf(t, fin)
	last := data[len(data)-1]
	require.Equal(t, "response.completed", gjson.Get(last, "type").String())
	require.Equal(t, "completed", gjson.Get(last, "response.status").String())
	require.Empty(t, DropCounts(), "缺 finishReason 不计数")
	require.Empty(t, m.Finish(), "第二次 Finish 必须为空")
}

// TestRespToGeminiStreamPromptFeedback 0 候选 + `blockReason` ⇒ 终态 incomplete/
// content_filter + 计 `prompt_feedback_block`（空 output）。
func TestRespToGeminiStreamPromptFeedback(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
	gemStreamFrame(t, m, `{"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":7,"candidatesTokenCount":4,"thoughtsTokenCount":20},"responseId":"r1"}`)
	out := gemStreamFrame(t, m, `{"promptFeedback":{"blockReason":"SAFETY"},"responseId":"r1"}`)
	data := framesOf(t, out)
	last := data[len(data)-1]
	require.Zero(t, gjson.Get(last, "response.usage.total_tokens").Int())
	require.Zero(t, gjson.Get(last, "response.usage.input_tokens_details.cached_tokens").Int())
	require.Zero(t, gjson.Get(last, "response.usage.output_tokens_details.reasoning_tokens").Int())
	require.Equal(t, "response.completed", gjson.Get(last, "type").String())
	require.Equal(t, "incomplete", gjson.Get(last, "response.status").String())
	require.Equal(t, "content_filter", gjson.Get(last, "response.incomplete_details.reason").String())
	require.Len(t, gjson.Get(last, "response.output").Array(), 0)
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|prompt_feedback_block"])
}

// TestRespToGeminiStreamError 上游错误帧 ⇒ `response.failed`（不发明正常终态、
// 不透传上游原文），且其后帧计 `frame_after_terminal`。
func TestRespToGeminiStreamError(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
	out := gemStreamFrame(t, m, `{"error":{"code":429,"message":"quota for key AIza-SECRET","status":"RESOURCE_EXHAUSTED"}}`)
	require.Contains(t, string(out), "response.failed")
	require.NotContains(t, string(out), "AIza-SECRET", "上游原文不得透给客户端")
	require.True(t, m.Done())

	// 终态后的帧：丢弃但**必须计数**（静默丢会让线上无法区分换算错误与上游异常）。
	out2, drop := m.Map("message", []byte(`{"candidates":[{"content":{"parts":[{"text":"late"}]},"index":0}]}`))
	require.Nil(t, out2)
	require.True(t, drop)
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|frame_after_terminal"])
}

// TestRespToGeminiStreamBadFrames 非法帧族逐个计数：非法 JSON、`[DONE]`（gemini
// 上游不该有，出现即计 `done_marker`）、空帧不计数。
func TestRespToGeminiStreamBadFrames(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		key  string
	}{
		{"invalid_json", `{not json`, "frame_invalid_json"},
		{"done_marker", `[DONE]`, "done_marker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			m := gemRespStreamGeminiMapper()
			out, drop := m.Map("message", []byte(tc.raw))
			require.Nil(t, out)
			require.True(t, drop)
			require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|"+tc.key])
			require.False(t, m.Done(), "坏帧不得终结流")
		})
	}
	t.Run("empty", func(t *testing.T) {
		ResetDropCounts()
		m := gemRespStreamGeminiMapper()
		out, drop := m.Map("message", []byte("  \n"))
		require.Nil(t, out)
		require.True(t, drop)
		require.Empty(t, DropCounts(), "空帧是心跳噪声，不计数")
	})
}

// TestRespToGeminiStreamMapDispatch A18：`Map` 的 gemini 源前置分派必须先于
// `Target() == FormatGemini` 早返回——否则 resp/mess 源会被当成「目标是 gemini ⇒
// 透传」而整帧原样吐出（客户端拿到的是 GenerateContentResponse）。
func TestRespToGeminiStreamMapDispatch(t *testing.T) {
	in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"STOP","index":0}],"responseId":"r1"}`
	for _, tc := range []struct {
		dir  domain.ProtocolConvert
		want string
	}{
		{domain.ProtocolConvertRespToGemini, "response.created"},
		{domain.ProtocolConvertMessToGemini, "message_start"},
	} {
		t.Run(string(tc.dir), func(t *testing.T) {
			ResetDropCounts()
			m := NewStreamMapper(tc.dir)
			out, _ := m.Map("message", []byte(in))
			require.NotEmpty(t, out)
			require.NotEqual(t, in, string(out), "不得透传上游帧")
			data := framesOf(t, out)
			require.Equal(t, tc.want, gjson.Get(data[0], "type").String(),
				"首帧必须是目标协议的起始事件")
		})
	}
}

// TestRespToGeminiStreamJSONValidAllFrames A8 的帧纪律（复用既有 `hasWireEnvelope`
// 反向断言：产物本身就是 wire 帧，故只查"每帧恰好一行 data"）。
func TestRespToGeminiStreamJSONValidAllFrames(t *testing.T) {
	ResetDropCounts()
	m := gemRespStreamGeminiMapper()
	for _, f := range []string{
		`{"candidates":[{"content":{"parts":[{"text":"a"},{"text":"b","thought":true},{"functionCall":{"name":"f","args":{}}}],"role":"model"},"index":0}],"responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"c"}],"role":"model"},"finishReason":"MAX_TOKENS","index":0}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1},"responseId":"r1"}`,
	} {
		out := gemStreamFrame(t, m, f)
		require.NotEmpty(t, out)
		require.False(t, strings.Contains(string(out), "data: [{"), "不得把多帧合成 JSON 数组（SSE 一帧一行）")
	}
	fin := m.Finish()
	require.Empty(t, fin, "MAX_TOKENS 已终结（incomplete 终态），Finish 不补第二份")
}

// TestGeminiCandidatesNonzeroPerFrame 多候选计数口径（errata E4 / B 侧评审）：
// **哪一个面在哪些帧出现多候选就计**，与「finishReason 帧」无关——上游可以在
// **非终帧**回多候选、末帧只留 1 个（resp 面曾经只在 finishReason 帧计 ⇒ 漏计）。
//
// 三面（resp 流式 / mess 流式 / 两面非流式）口径必须一致：同一段帧序列喂给两个
// 叶，计数必须相同。
func TestGeminiCandidatesNonzeroPerFrame(t *testing.T) {
	key := func(dir domain.ProtocolConvert) string {
		return string(dir) + "|resp|candidates_nonzero"
	}
	// 帧序列：首帧 2 候选（无 finishReason）、次帧 1 候选（带 finishReason）。
	// 预期恰好 1 次（多候选出现过一帧）。
	multiFirst := []string{
		`{"candidates":[
			{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0},
			{"content":{"parts":[{"text":"b"}],"role":"model"},"index":1}],"responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"c"}],"role":"model"},"finishReason":"STOP","index":0}],"responseId":"r1"}`,
	}
	// 帧序列：首帧 1 候选、次帧 2 候选（带 finishReason）⇒ 同样恰好 1 次。
	multiLast := []string{
		`{"candidates":[{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0}],"responseId":"r1"}`,
		`{"candidates":[
			{"content":{"parts":[{"text":"b"}],"role":"model"},"finishReason":"STOP","index":0},
			{"content":{"parts":[{"text":"c"}],"role":"model"},"index":1}],"responseId":"r1"}`,
	}
	// 帧序列：两帧各 2 候选 ⇒ 计 2 次（每帧一次，不合并成一帧的"发生过"）。
	multiTwice := []string{
		`{"candidates":[
			{"content":{"parts":[{"text":"a"}],"role":"model"},"index":0},
			{"content":{"parts":[{"text":"b"}],"role":"model"},"index":1}],"responseId":"r1"}`,
		`{"candidates":[
			{"content":{"parts":[{"text":"c"}],"role":"model"},"finishReason":"STOP","index":0},
			{"content":{"parts":[{"text":"d"}],"role":"model"},"index":1}],"responseId":"r1"}`,
	}
	cases := []struct {
		name  string
		frame []string
		want  int64
	}{
		{"multi_in_first_frame", multiFirst, 1},
		{"multi_in_last_frame", multiLast, 1},
		{"multi_in_two_frames", multiTwice, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// resp 叶
			ResetDropCounts()
			mr := gemRespStreamGeminiMapper()
			for _, f := range tc.frame {
				_ = gemStreamFrame(t, mr, f)
			}
			_ = mr.Finish()
			gotResp := DropCounts()[key(domain.ProtocolConvertRespToGemini)]

			// mess 叶（同一段帧序列）
			ResetDropCounts()
			mm := gemMessStreamGeminiMapper()
			for _, f := range tc.frame {
				_ = gemStreamFrame(t, mm, f)
			}
			_ = mm.Finish()
			gotMess := DropCounts()[key(domain.ProtocolConvertMessToGemini)]

			require.Equal(t, tc.want, gotResp, "resp 面：多候选计数（出现即计，不看 finishReason 帧）")
			require.Equal(t, gotResp, gotMess, "三面口径一致：resp 与 mess 的计数必须相同")
		})
	}
}
