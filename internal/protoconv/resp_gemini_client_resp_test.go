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

// gemini 上游 → resp 客户端的**非流式响应面**（spec resp-mess-to-gemini §4.6.1 / A6）。

// geminiFinishOracle 23 值停因表的**独立预言机**（测试侧逐字重写一遍，不复用生产
// 表）：chat/respStatus/respIncomplete/messStop 是三面的语义，drop 是族计数键。
//
// 与生产表分开写是**故意**的：两边都错才算漏（同表自测等于没测）。生产表的
// gem 集合与本表必须一一对应（TestGeminiFinishTableShape 钉住）。
//
// **这是 A5 的 BASE 对照表**：`chat` 列的 23 个值逐字抄自 BASE `5604d131` 的
// `gemini_source.go` 的 `geminiFinishToChat`（**该函数与它的表已随 S3 删除**，
// 现在只有一个 `geminiFinishRows` + 三个投影），resp/mess 两列抄自 BASE 的
// `contentmodel.go` `geminiClientFinishRows`。合并后三面**逐值**与本表相同，唯一
// 允许的差异是「有 functionCall 时现在会计数」（值不变、计数新增）。
var geminiFinishOracle = []struct {
	gem        string
	chat       string
	respStatus string
	respIncomp string
	messStop   string
	drop       string
}{
	{"STOP", "stop", "completed", "", "end_turn", ""},
	{"MAX_TOKENS", "length", "incomplete", "max_output_tokens", "max_tokens", ""},
	// 策略拦截族（10）：chat = content_filter，resp = incomplete/content_filter，mess = refusal。
	{"SAFETY", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"RECITATION", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"LANGUAGE", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"BLOCKLIST", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"PROHIBITED_CONTENT", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"SPII", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"IMAGE_SAFETY", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"IMAGE_PROHIBITED_CONTENT", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"IMAGE_RECITATION", "content_filter", "incomplete", "content_filter", "refusal", ""},
	{"PUP_LIMITED_DISABLED", "content_filter", "incomplete", "content_filter", "refusal", ""},
	// 工具异常族（3）：落正常完结值 **并计数**（不冒充成功也不冒充拦截）。
	{"MALFORMED_FUNCTION_CALL", "stop", "completed", "", "end_turn", geminiRespDropToolAnomaly},
	{"UNEXPECTED_TOOL_CALL", "stop", "completed", "", "end_turn", geminiRespDropToolAnomaly},
	{"TOO_MANY_TOOL_CALLS", "stop", "completed", "", "end_turn", geminiRespDropToolAnomaly},
	// 降级族（6）：同上，另一个族键。
	{"MALFORMED_RESPONSE", "stop", "completed", "", "end_turn", geminiRespDropDegraded},
	{"ESCALATION", "stop", "completed", "", "end_turn", geminiRespDropDegraded},
	{"IMAGE_OTHER", "stop", "completed", "", "end_turn", geminiRespDropDegraded},
	{"NO_IMAGE", "stop", "completed", "", "end_turn", geminiRespDropDegraded},
	{"CONTINUATION", "stop", "completed", "", "end_turn", geminiRespDropDegraded},
	{"MISSING_THOUGHT_SIGNATURE", "stop", "completed", "", "end_turn", geminiRespDropDegraded},
	{"FINISH_REASON_UNSPECIFIED", "stop", "completed", "", "end_turn", ""},
	{"OTHER", "stop", "completed", "", "end_turn", ""},
}

// TestGeminiFinishTableShape S3：**只有一张**表（23 行），gem 集合与预言机一一
// 对应，且每个 gem 都能被 `geminiClientFinishRowOf` 按**键**查到（行序无语义）。
func TestGeminiFinishTableShape(t *testing.T) {
	require.Len(t, geminiFinishRows, 23, "官方枚举 23 值（唯一一张表，chat/resp/mess 三面共用）")
	require.Len(t, geminiFinishOracle, 23)

	prod := map[string]bool{}
	for _, r := range geminiFinishRows {
		require.False(t, prod[r.gem], "重复登记的 finishReason：%q", r.gem)
		prod[r.gem] = true
	}
	for _, o := range geminiFinishOracle {
		require.True(t, prod[o.gem], "生产表缺 %q", o.gem)
		rw, ok := geminiClientFinishRowOf(o.gem)
		require.True(t, ok, "%q 必须能按键查到", o.gem)
		require.Equal(t, o.gem, rw.gem)
	}
	require.Len(t, prod, 23, "生产表恰好 23 个不同 gem")
}

// TestGeminiFinishFacesBaseParity A5：23 值 × 三面输出与 **BASE 逐项相同**
// （BASE 值见 `geminiFinishOracle` 的注释），外加三条口径断言：
//
//  1. 未知值 ⇒ 三面都计 `finish_reason_unmapped` 且各落默认值
//     （chat stop / resp completed / mess end_turn）；
//  2. `MALFORMED_FUNCTION_CALL` + hasToolCall ⇒ chat `tool_calls` / mess `tool_use`
//     **且** `finish_reason_tool_anomaly` 各计 1（修复点：覆盖在计数之后）；
//  3. 空串（上游没给 finishReason）⇒ 三面都**不计数**。
func TestGeminiFinishFacesBaseParity(t *testing.T) {
	chatDir := domain.ProtocolConvertChatToGemini
	respDir := domain.ProtocolConvertRespToGemini
	messDir := domain.ProtocolConvertMessToGemini
	countOf := func(dir domain.ProtocolConvert, key string) int64 {
		if key == "" {
			return 0
		}
		return DropCounts()[string(dir)+"|resp|"+key]
	}

	for _, o := range geminiFinishOracle {
		t.Run(o.gem, func(t *testing.T) {
			// chat 面：值 + 计数（BASE 值不变）。
			want := int64(0)
			if o.drop != "" {
				want = 1
			}
			ResetDropCounts()
			require.Equal(t, o.chat, geminiChatFinishOf(o.gem, chatDir, false))
			require.Equal(t, want, countOf(chatDir, o.drop), "chat 面计数与表同源")

			// resp 面：值 + 计数（调用方无条件计 drop）。
			ResetDropCounts()
			status, incomp, drop := geminiFinishToResp(o.gem)
			require.Equal(t, o.respStatus, status)
			require.Equal(t, o.respIncomp, incomp)
			require.Equal(t, o.drop, drop)

			// mess 面（无工具调用）：值 + 计数与表同源。mess 面的计数点在**调用方**
			// （`gin` 的两个叶子都写 `if drop != "" { noteRespDrop(...) }`），这里照抄。
			countMessDrop := func(drop string) int64 {
				if drop != "" {
					noteRespDrop(messDir, drop)
				}
				return countOf(messDir, drop)
			}
			ResetDropCounts()
			stop, mdrop := geminiStopToMess(o.gem, false)
			require.Equal(t, o.messStop, stop)
			require.Equal(t, o.drop, mdrop)
			require.Equal(t, want, countMessDrop(mdrop))

			// 有工具调用：客户端可见值被覆盖，**drop 照表返回**（三面统一计数）。
			ResetDropCounts()
			stop, mdrop = geminiStopToMess(o.gem, true)
			require.Equal(t, "tool_use", stop)
			require.Equal(t, o.drop, mdrop, "覆盖在计数之后：drop 不许被吞")
			require.Equal(t, want, countMessDrop(mdrop))

			// chat 面同样覆盖但计数不变（A5 修复点的另一面）。
			ResetDropCounts()
			require.Equal(t, "tool_calls", geminiChatFinishOf(o.gem, chatDir, true))
			require.Equal(t, want, countOf(chatDir, o.drop), "chat 面有工具调用时同样计数")
		})
	}

	t.Run("unknown", func(t *testing.T) {
		ResetDropCounts()
		require.Equal(t, "stop", geminiChatFinishOf("NO_SUCH_REASON", chatDir, false))
		status, incomp, drop := geminiFinishToResp("NO_SUCH_REASON")
		require.Equal(t, "completed", status)
		require.Empty(t, incomp)
		require.Equal(t, geminiRespDropFinishUnmapped, drop)
		stop, mdrop := geminiStopToMess("NO_SUCH_REASON", false)
		require.Equal(t, "end_turn", stop)
		require.Equal(t, geminiRespDropFinishUnmapped, mdrop)

		// chat 面内部计数 + resp/mess 由调用方计数 ⇒ 三面各 1。
		require.Equal(t, int64(1), countOf(chatDir, geminiRespDropFinishUnmapped))
		noteRespDrop(respDir, drop)
		noteRespDrop(messDir, mdrop)
		require.Equal(t, int64(1), countOf(respDir, geminiRespDropFinishUnmapped))
		require.Equal(t, int64(1), countOf(messDir, geminiRespDropFinishUnmapped))
	})

	t.Run("empty", func(t *testing.T) {
		ResetDropCounts()
		require.Equal(t, "stop", geminiChatFinishOf("", chatDir, false))
		require.Equal(t, "tool_calls", geminiChatFinishOf("", chatDir, true))
		status, incomp, drop := geminiFinishToResp("")
		require.Equal(t, "completed", status)
		require.Empty(t, incomp)
		require.Empty(t, drop)
		stop, mdrop := geminiStopToMess("", false)
		require.Equal(t, "end_turn", stop)
		require.Empty(t, mdrop)
		require.Empty(t, DropCounts(), "空 finishReason 三面都不计数")
	})

	t.Run("tool_anomaly_counts_after_override", func(t *testing.T) {
		ResetDropCounts()
		require.Equal(t, "tool_calls", geminiChatFinishOf("MALFORMED_FUNCTION_CALL", chatDir, true))
		require.Equal(t, int64(1), countOf(chatDir, geminiRespDropToolAnomaly))
		stop, drop := geminiStopToMess("MALFORMED_FUNCTION_CALL", true)
		require.Equal(t, "tool_use", stop)
		require.Equal(t, geminiRespDropToolAnomaly, drop)
		noteRespDrop(messDir, drop)
		require.Equal(t, int64(1), countOf(messDir, geminiRespDropToolAnomaly))
		require.Len(t, DropCounts(), 2, "两面各一个键，其余不计数")
	})
}

// TestGeminiFinishToRespTable A6：逐 23 值断言 `geminiFinishToResp` 的两个返回值
// 与族计数键（0 alloc 由 A17 的 bench 承担）。
func TestGeminiFinishToRespTable(t *testing.T) {
	for _, o := range geminiFinishOracle {
		t.Run(o.gem, func(t *testing.T) {
			status, incomp, drop := geminiFinishToResp(o.gem)
			require.Equal(t, o.respStatus, status)
			require.Equal(t, o.respIncomp, incomp)
			require.Equal(t, o.drop, drop)
		})
	}
	// 未登记值：completed + `finish_reason_unmapped`（不冒充 content_filter）。
	status, incomp, drop := geminiFinishToResp("NO_SUCH_REASON")
	require.Equal(t, "completed", status)
	require.Empty(t, incomp)
	require.Equal(t, geminiRespDropFinishUnmapped, drop)
	// 空串（上游没给 finishReason）⇒ completed 且**不计数**（截断流不等于未知枚举）。
	status, incomp, drop = geminiFinishToResp("")
	require.Equal(t, "completed", status)
	require.Empty(t, incomp)
	require.Empty(t, drop)
}

// TestRespToGeminiResponseText §4.6.1 的 output[] 形状/顺序与 id 规则：
// reasoning → message → function_call，id 为 `rs_/msg_/fc_` + responseId 基 + 序号，
// 响应 id 为 `resp_<responseId>`。
func TestRespToGeminiResponseText(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[{"content":{"parts":[
		{"text":"think","thought":true},
		{"text":"hello"},
		{"functionCall":{"name":"f","args":{"a":1}}}
	],"role":"model"},"finishReason":"STOP","index":0}],
	"modelVersion":"gemini-2.5-pro","responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)

	require.Equal(t, "resp_r1", gjson.GetBytes(out, "id").String())
	require.Equal(t, "response", gjson.GetBytes(out, "object").String())
	require.Equal(t, "completed", gjson.GetBytes(out, "status").String())
	require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(out, "model").String())

	items := gjson.GetBytes(out, "output").Array()
	require.Len(t, items, 3)
	require.Equal(t, []string{"reasoning", "message", "function_call"},
		[]string{items[0].Get("type").String(), items[1].Get("type").String(), items[2].Get("type").String()},
		"output 顺序：reasoning → message → function_call")
	require.Equal(t, "rs_r1_0", items[0].Get("id").String())
	require.Equal(t, "think", items[0].Get("summary.0.text").String())
	require.Equal(t, "msg_r1_0", items[1].Get("id").String())
	require.Equal(t, "assistant", items[1].Get("role").String())
	require.Equal(t, "hello", items[1].Get("content.0.text").String())
	require.Equal(t, "output_text", items[1].Get("content.0.type").String())
	require.Equal(t, "fc_r1_0", items[2].Get("id").String())
	require.Equal(t, "call_0", items[2].Get("call_id").String())
	require.Equal(t, "f", items[2].Get("name").String())
	require.Equal(t, `{"a":1}`, items[2].Get("arguments").String(),
		"resp 的 `arguments` 是**字符串**（JSON 文本），不是对象")
	require.Empty(t, DropCounts(), "正常 STOP 不计数")
}

// TestRespToGeminiResponseIDFallback 缺 `responseId` ⇒ `resp_gemini`（确定性兜底，
// 不随机、不用上游 model 当 id）。
func TestRespToGeminiResponseIDFallback(t *testing.T) {
	out, err := ConvertResponse([]byte(`{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"STOP","index":0}]}`),
		domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, "resp_gemini", gjson.GetBytes(out, "id").String())
	require.Equal(t, "msg_gemini_0", gjson.GetBytes(out, "output.0.id").String())
}

// TestRespToGeminiResponseUsage A6 的 usage 全字段：input 是 **gross**（含缓存）、
// output 含 thoughts、`output_tokens_details.reasoning_tokens` 单列、`total_tokens`
// 取上游 `totalTokenCount`，且**没有** `cache_write_tokens`（gemini 无写缓存计量）。
func TestRespToGeminiResponseUsage(t *testing.T) {
	in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"STOP","index":0}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,
		"cachedContentTokenCount":3,"totalTokenCount":16},"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, int64(10), gjson.GetBytes(out, "usage.input_tokens").Int(), "input = gross（含缓存）")
	require.Equal(t, int64(3), gjson.GetBytes(out, "usage.input_tokens_details.cached_tokens").Int())
	require.Equal(t, int64(6), gjson.GetBytes(out, "usage.output_tokens").Int(), "output 含 thoughts")
	require.Equal(t, int64(2), gjson.GetBytes(out, "usage.output_tokens_details.reasoning_tokens").Int())
	require.Equal(t, int64(16), gjson.GetBytes(out, "usage.total_tokens").Int())
	require.False(t, gjson.GetBytes(out, "usage.input_tokens_details.cache_write_tokens").Exists(),
		"gemini 无缓存写计量：不得发明该字段")
}

// TestRespToGeminiResponseUsageNoTotal 上游缺 `totalTokenCount` ⇒ input+output 兜底
// （不写 0：resp 客户端的 total 是**必填**且被计费面读取）。
func TestRespToGeminiResponseUsageNoTotal(t *testing.T) {
	in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"STOP","index":0}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4},"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, int64(14), gjson.GetBytes(out, "usage.total_tokens").Int())
}

// TestRespToGeminiResponsePromptFeedback 0 候选 + `blockReason` ⇒
// incomplete/content_filter + 计 `prompt_feedback_block`（output 为空）。
func TestRespToGeminiResponsePromptFeedback(t *testing.T) {
	ResetDropCounts()
	out, err := ConvertResponse([]byte(`{"promptFeedback":{"blockReason":"SAFETY"},"responseId":"r1"}`),
		domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, "incomplete", gjson.GetBytes(out, "status").String())
	require.Equal(t, "content_filter", gjson.GetBytes(out, "incomplete_details.reason").String())
	require.Len(t, gjson.GetBytes(out, "output").Array(), 0)
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|prompt_feedback_block"])
}

// TestRespToGeminiResponseMultiCandidate 多候选只取 candidates[0]，内容丢弃并计
// `candidates_nonzero`（本响应面**唯一**计数点多候选的开口）。
func TestRespToGeminiResponseMultiCandidate(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[
		{"content":{"parts":[{"text":"first"}],"role":"model"},"finishReason":"STOP","index":0},
		{"content":{"parts":[{"text":"second"}],"role":"model"},"index":1}],"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, "first", gjson.GetBytes(out, "output.0.content.0.text").String())
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|candidates_nonzero"])
}

// TestRespToGeminiResponseUnknownParts 无载体的 part 族键逐个计数（inlineData /
// fileData / executableCode / codeExecutionResult / thoughtSignature），且不影响
// 同候选中合法 part 的产出。
func TestRespToGeminiResponseUnknownParts(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[{"content":{"parts":[
		{"inlineData":{"mimeType":"image/png","data":"AA"}},
		{"fileData":{"fileUri":"u"}},
		{"executableCode":{"code":"1"}},
		{"codeExecutionResult":{"output":"o"}},
		{"text":"ok","thoughtSignature":"sig"}
	],"role":"model"},"finishReason":"STOP","index":0}],"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, "ok", gjson.GetBytes(out, "output.0.content.0.text").String())
	drops := DropCounts()
	for _, k := range []string{"parts_inline_data", "parts_file_data", "parts_executable_code",
		"parts_code_execution_result", "thought_signature"} {
		require.Equal(t, int64(1), drops[string(domain.ProtocolConvertRespToGemini)+"|resp|"+k], "必须计 %q", k)
	}
}

// TestRespToGeminiResponseFinishAnomaly 工具异常族 ⇒ completed **且**计数（A6 的
// 「含 MALFORMED_*/未登记值」两格）。
func TestRespToGeminiResponseFinishAnomaly(t *testing.T) {
	ResetDropCounts()
	in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"MALFORMED_FUNCTION_CALL","index":0}],"responseId":"r1"}`
	out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
	require.NoError(t, err)
	require.Equal(t, "completed", gjson.GetBytes(out, "status").String())
	require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|"+geminiRespDropToolAnomaly])

	t.Run("unmapped", func(t *testing.T) {
		ResetDropCounts()
		in := `{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":"NO_SUCH_REASON","index":0}],"responseId":"r1"}`
		out, err := ConvertResponse([]byte(in), domain.ProtocolConvertRespToGemini)
		require.NoError(t, err)
		require.Equal(t, "completed", gjson.GetBytes(out, "status").String())
		require.Equal(t, int64(1), DropCounts()[string(domain.ProtocolConvertRespToGemini)+"|resp|"+geminiRespDropFinishUnmapped])
	})
}

// TestGeminiFinishTablesZeroAlloc A17 的分配面：唯一表 `geminiFinishRows` 的三投影
// 查表（终止帧/非流式收尾各查一次）**不许分配**——`geminiClientFinishRowOf` 是线性
// 字符串比较 + 值类型返回；一旦有人改成 map 或返回指针，逐流一次的查表就开始逃逸。
func TestGeminiFinishTablesZeroAlloc(t *testing.T) {
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _, _ = geminiFinishToResp("MALFORMED_FUNCTION_CALL") }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = geminiStopToMess("SAFETY", false) }))
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = geminiStopToMess("STOP", true) }))
}
