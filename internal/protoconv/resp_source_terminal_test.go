// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// RESP 源终态判据与收尾路径（spec backlog-behavior-fixes S2 / A4）。
//
// 两份字面量 switch（chat 客户端一份、mess 客户端一份）是 `response.incomplete`
// 漏收尾的成因：上游截断时（max_output_tokens / content_filter，客户端侧完全合法
// 的一轮）两个客户端都拿不到任何终止帧，只能等连接关闭。判据归一到
// `RespSourceTerminal` 后，本文件钉住三件事：
//  1. 判据表本身（三个终态事件 + 非终态事件）；
//  2. **两个客户端**都按「同一条收尾路径」处理 incomplete：停因走既有换算表
//     （length / content_filter）、usage 照给、终态帧恰好一次；
//  3. 终态之后的 `response.completed` 不再产第二份终态（`m.done` 是吸收态）。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// respCreatedFrame / respDeltaFrame 一轮的正常前导帧。
const (
	respCreatedFrame = `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"gpt-4o","created_at":1}}`
	respDeltaFrame   = `{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"he"}`
)

// respIncompleteFrame 截断终态帧（max_output_tokens）：带 usage——它是那一轮
// **唯一**的用量。
const respIncompleteFrame = `{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10,"input_tokens_details":{"cached_tokens":1}}}}`

// respIncompleteFilterFrame content_filter 截断：chat 侧 finish_reason 必须是
// content_filter（不是 length）。
const respIncompleteFilterFrame = `{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}`

// respCompletedFrame 正常终态（incomplete 之后再来的那一帧必须是空操作）。
const respCompletedFrame = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":99,"output_tokens":99,"total_tokens":198}}}`

// Incomplete arguments must not become executable empty calls in object-only formats.
func TestRespSourceIncompleteToolArguments(t *testing.T) {
	const body = `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":29,"output_tokens":16},"output":[
		{"type":"function_call","name":"cut","arguments":"{\"q\":"},
		{"type":"function_call","name":"missing"},
		{"type":"function_call","name":"null","arguments":null},
		{"type":"function_call","name":"json_null","arguments":"null"},
		{"type":"function_call","name":"array","arguments":"[]"},
		{"type":"function_call","name":"scalar","arguments":"42"},
		{"type":"message","content":[{"type":"output_text","text":"kept"}]},
		{"type":"function_call","name":"valid","call_id":"v","arguments":"{\"q\":1}"},
		{"type":"function_call","name":"empty","call_id":"e","arguments":"{}"}]}`
	for _, tc := range []struct {
		dir               domain.ProtocolConvert
		parts, want, drop string
	}{
		{domain.ProtocolConvertMessToResp, "content", `[{"type":"text","text":"kept"},{"type":"tool_use","name":"valid","id":"v","input":{"q":1}},{"type":"tool_use","name":"empty","id":"e","input":{}}]`, "bad_tool_arguments"},
		{domain.ProtocolConvertGeminiToResp, "candidates.0.content.parts", `[{"text":"kept"},{"functionCall":{"name":"valid","args":{"q":1}}},{"functionCall":{"name":"empty","args":{}}}]`, "tool_arguments_nonjson"},
	} {
		t.Run(string(tc.dir), func(t *testing.T) {
			ResetDropCounts()
			t.Cleanup(ResetDropCounts)
			out, err := ConvertResponse([]byte(body), tc.dir)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, gjson.GetBytes(out, tc.parts).Raw)
			require.EqualValues(t, 6, DropCounts()[string(tc.dir)+"|resp|"+tc.drop])

			out, err = ConvertResponse([]byte(strings.Replace(body, `"incomplete"`, `"completed"`, 1)), tc.dir)
			require.NoError(t, err)
			require.Len(t, gjson.GetBytes(out, tc.parts).Array(), 9, "completed keeps the old fallback")
		})
	}
}

// TestRespSourceTerminalTable 判据表：三个终态事件 + 非终态（含 `[DONE]`、
// 空事件名、大小写不符、前缀相同但不同的名字）。
func TestRespSourceTerminalTable(t *testing.T) {
	for _, tc := range []struct {
		name string
		want RespSourceStatus
	}{
		{"response.completed", RespSourceCompleted},
		{"response.incomplete", RespSourceIncomplete},
		{"response.failed", RespSourceFailed},
		// 非终态：热路径主体
		{"response.output_text.delta", RespSourceAlive},
		{"response.created", RespSourceAlive},
		{"response.output_item.done", RespSourceAlive},
		{"response.function_call_arguments.delta", RespSourceAlive},
		// 边界：大小写/前后缀/空值都不是终态（判据是精确相等，不做子串匹配）
		{"Response.Completed", RespSourceAlive},
		{"response.completedx", RespSourceAlive},
		{"completed", RespSourceAlive},
		{"", RespSourceAlive},
		{"[DONE]", RespSourceAlive},
	} {
		require.Equal(t, tc.want, RespSourceTerminal(tc.name), "事件名 %q", tc.name)
	}
}

// TestRespSourceIncompleteClosesChatClient A4（chat 客户端）：incomplete 与
// completed 走**同一条**收尾路径 ⇒ 停因 → usage-only → [DONE] 三样各恰好一次，
// 且其后再来的 completed 不再产第二份终态。
func TestRespSourceIncompleteClosesChatClient(t *testing.T) {
	for _, tc := range []struct {
		name       string
		frame      string
		wantFinish string
		wantUsage  []string
	}{
		{
			name: "max_output_tokens", frame: respIncompleteFrame,
			wantFinish: `"finish_reason":"length"`,
			// chat 面 usage 是 **gross**（转换器只搬运，净额折算在 proxy 的落账侧
			// usage_extract），cache 分量原样带在 prompt_tokens_details 里。
			wantUsage: []string{`"prompt_tokens":7`, `"completion_tokens":3`, `"cached_tokens":1`},
		},
		{
			name: "content_filter", frame: respIncompleteFilterFrame,
			wantFinish: `"finish_reason":"content_filter"`,
			wantUsage:  []string{`"prompt_tokens":4`, `"completion_tokens":2`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewStreamMapper(domain.ProtocolConvertChatToResp)
			var out []byte
			for _, f := range []struct{ name, data string }{
				{"response.created", respCreatedFrame},
				{"response.output_text.delta", respDeltaFrame},
				{"response.incomplete", tc.frame},
			} {
				got, drop := m.Map(f.name, []byte(f.data))
				if !drop {
					out = append(out, got...)
				}
			}
			body := string(out)
			require.Contains(t, body, `"content":"he"`, "内容帧照常映射")
			require.Equal(t, 1, strings.Count(body, tc.wantFinish), "截断停因恰好一次：%q", body)
			require.Equal(t, 1, strings.Count(body, `"choices":[]`), "usage-only 帧恰好一次：%q", body)
			for _, want := range tc.wantUsage {
				require.Contains(t, body, want, "截断轮的 usage 必须给出（它是那一轮唯一的用量）：%q", body)
			}
			require.Equal(t, 1, strings.Count(body, "data: [DONE]"), "[DONE] 恰好一次：%q", body)
			require.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"), "收尾就是 [DONE]：%q", body)
			require.True(t, m.Done(), "终态已交付 ⇒ 谓词为真")

			// 终态之后的 completed：吸收态 ⇒ 零字节（`m.done` 已置位）。
			after, drop := m.Map("response.completed", []byte(respCompletedFrame))
			require.True(t, drop, "终态之后的帧丢弃")
			require.Empty(t, after, "不得产第二份终态（客户端 SDK 会报错）")
			require.Empty(t, m.FinishOnce(), "FinishOnce 同样空转（幂等门在 protoconv 一处）")
		})
	}
}

// TestRespSourceIncompleteClosesMessClient A4（mess 客户端）：同一条收尾路径 ⇒
// 未闭合块补 stop + message_delta（stop_reason 走 Anthropic 词表）+ message_stop，
// 各恰好一次；其后的 completed 不再产第二份。
func TestRespSourceIncompleteClosesMessClient(t *testing.T) {
	for _, tc := range []struct {
		name      string
		frame     string
		wantStop  string
		wantUsage []string
	}{
		{
			name: "max_output_tokens", frame: respIncompleteFrame,
			wantStop: `"stop_reason":"max_tokens"`,
			// anthropic 面 input 是 net（7 − cache_read 1）= 6，output 3
			wantUsage: []string{`"input_tokens":6`, `"output_tokens":3`},
		},
		{
			name: "content_filter", frame: respIncompleteFilterFrame,
			wantStop:  `"stop_reason":"refusal"`,
			wantUsage: []string{`"input_tokens":4`, `"output_tokens":2`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewStreamMapper(domain.ProtocolConvertMessToResp)
			var out []byte
			for _, f := range []struct{ name, data string }{
				{"response.created", respCreatedFrame},
				{"response.output_text.delta", respDeltaFrame},
				{"response.incomplete", tc.frame},
			} {
				got, drop := m.Map(f.name, []byte(f.data))
				if !drop {
					out = append(out, got...)
				}
			}
			body := string(out)
			require.Contains(t, body, `"text":"he"`, "内容帧照常映射")
			require.Equal(t, 1, strings.Count(body, tc.wantStop), "截断停因恰好一次：%q", body)
			for _, want := range tc.wantUsage {
				require.Contains(t, body, want, "截断轮的 usage 必须给出：%q", body)
			}
			// 数 event 行：`"type":"message_delta"` 也在 data 行里，数子串会得 2。
			require.Equal(t, 1, strings.Count(body, "event: message_delta"), "message_delta 恰好一次：%q", body)
			require.Equal(t, 1, strings.Count(body, "event: message_stop"), "message_stop 恰好一次：%q", body)
			require.True(t, m.Done())

			after, drop := m.Map("response.completed", []byte(respCompletedFrame))
			require.True(t, drop, "终态之后的帧丢弃")
			require.Empty(t, after, "不得产第二份终态")
			require.Empty(t, m.FinishOnce())
		})
	}
}

// TestRespSourceIncompleteWithoutBodyStatusKeepsTruncation 非规范帧：事件名是
// 权威终态——帧体漏写 `response.status` 时也不许把截断轮退化成 stop/end_turn。
func TestRespSourceIncompleteWithoutBodyStatusKeepsTruncation(t *testing.T) {
	frame := `{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":2}}}`
	m := NewStreamMapper(domain.ProtocolConvertChatToResp)
	got, drop := m.Map("response.incomplete", []byte(frame))
	require.False(t, drop)
	require.Contains(t, string(got), `"finish_reason":"length"`, "事件名 authoritative：%q", string(got))

	m2 := NewStreamMapper(domain.ProtocolConvertMessToResp)
	got2, drop := m2.Map("response.incomplete", []byte(frame))
	require.False(t, drop)
	require.Contains(t, string(got2), `"stop_reason":"max_tokens"`, "事件名 authoritative：%q", string(got2))
}

// TestRespSourceFailedUnchanged `response.failed` 语义**不变**（S2 只挪
// incomplete）：chat 客户端 = data-only error 帧 + [DONE]；mess 客户端 = error
// 事件。终态之后的 failed 也不产第二份。
func TestRespSourceFailedUnchanged(t *testing.T) {
	failed := `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":9,"output_tokens":9}}}`

	m := NewStreamMapper(domain.ProtocolConvertChatToResp)
	got, drop := m.Map("response.failed", []byte(failed))
	require.False(t, drop)
	body := string(got)
	require.Contains(t, body, `data: {"error":{"message":"boom"}}`, "failed → data-only error 帧：%q", body)
	require.Equal(t, 1, strings.Count(body, "data: [DONE]"), "failed 也以 [DONE] 收尾：%q", body)
	require.NotContains(t, body, `"choices"`, "failed 不产 choices chunk：%q", body)

	m2 := NewStreamMapper(domain.ProtocolConvertMessToResp)
	got2, drop := m2.Map("response.failed", []byte(failed))
	require.False(t, drop)
	require.Contains(t, string(got2), `"type":"error"`, "mess → error 事件：%q", string(got2))
}
