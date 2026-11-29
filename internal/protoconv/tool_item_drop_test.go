// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// 宿主工具 item 的转换归因（spec 2026-11-29 hosted-tool-call-billing §6.1
// #56/#57 / §4.8）：网关已按次计费的 item 在 chat/mess 目标里无载体 ⇒ 丢弃必须
// 可见，且键里的方向是**转换器实际值**（客户端协议 → 上游协议）。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// respToolItem 宿主工具 item 的 wire 形态。
func respToolItem(typ string) string {
	return `{"type":"` + typ + `","id":"x_1","status":"completed","action":{"type":"search","query":"q"}}`
}

// respCompletedWithOutput 一份带 output 的 responses 非流式响应体。
func respCompletedWithOutput(items string) string {
	return `{"id":"rsp_1","object":"response","status":"completed","model":"m","output":` + items +
		`,"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
}

// dropKey 拼出 DropCounts 的键（冷路径测试专用）。
func dropKey(dir domain.ProtocolConvert, field string) string {
	return string(dir) + dropKeySep + DropFaceResp.String() + dropKeySep + field
}

// oppositeDir 反向键（按函数名推导的错误实现会写到这里）。
func oppositeDir(dir domain.ProtocolConvert) domain.ProtocolConvert {
	if dir == domain.ProtocolConvertChatToResp {
		return domain.ProtocolConvertRespToChat
	}
	return domain.ProtocolConvertRespToMess
}

// requireToolItemDrop 断言该方向/字段被计入恰好 1 次，且反方向键恒 0。
func requireToolItemDrop(t *testing.T, dir domain.ProtocolConvert, field string) {
	t.Helper()
	counts := DropCounts()
	require.Equal(t, int64(1), counts[dropKey(dir, field)],
		"归因键必须是 %q（dir 取转换器实际值，v7 修正）", dropKey(dir, field))
	require.Zero(t, counts[dropKey(oppositeDir(dir), field)],
		"反方向键不得被写（%q 恒 0）", dropKey(oppositeDir(dir), field))
}

// TestConvertedStreamDropNoteCountsToolItems 流式落点（#56）：两个方向各一例，
// 走 `StreamMapper` 的 `response.output_item.done`（流式只在该帧归因；completed
// 不逐 item 计，否则同一 item 会被计多次）。
//
// 每例发**同一 item 的 added + done 两帧**：added 分支必须仍是 no-op、只由 done
// 归因一次（spec Minor-3：钉住"added 分支不得改动"；若 added 也归因就是双计，本
// 用例的"恰好 1"断言会红）。两方向的 item 类型与键前缀一致（web_search_call →
// tool_item_web_search_call；spec §6.1 #56 的 messages 方向即 web_search）。
func TestConvertedStreamDropNoteCountsToolItems(t *testing.T) {
	cases := []struct {
		name  string
		dir   domain.ProtocolConvert
		typ   string
		field string
	}{
		{"chat_to_resp", domain.ProtocolConvertChatToResp, "web_search_call", "tool_item_web_search_call"},
		{"mess_to_resp", domain.ProtocolConvertMessToResp, "web_search_call", "tool_item_web_search_call"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			item := respToolItem(tc.typ)
			m := NewStreamMapper(tc.dir)
			m.Map("response.output_item.added",
				[]byte(`{"type":"response.output_item.added","output_index":0,"item":`+item+`}`))
			require.Zero(t, DropCounts()[dropKey(tc.dir, tc.field)],
				"output_item.added 不得归因（added 分支必须 no-op，否则 added+done 双计）")
			m.Map("response.output_item.done",
				[]byte(`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`))
			m.Finish()
			requireToolItemDrop(t, tc.dir, tc.field) // 恰好 1；反方向键恒 0
			ResetDropCounts()
		})
	}
}

// TestConvertedNonStreamDropNoteCountsToolItems 非流式落点（#57）：两个方向各自
// 断言对应键；各用例前 `ResetDropCounts()`。
func TestConvertedNonStreamDropNoteCountsToolItems(t *testing.T) {
	cases := []struct {
		name  string
		dir   domain.ProtocolConvert
		typ   string
		field string
	}{
		{"chat_to_resp", domain.ProtocolConvertChatToResp, "web_search_call", "tool_item_web_search_call"},
		{"mess_to_resp", domain.ProtocolConvertMessToResp, "file_search_call", "tool_item_file_search_call"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetDropCounts()
			out, err := ConvertResponse([]byte(respCompletedWithOutput(`[`+respToolItem(tc.typ)+`]`)), tc.dir)
			require.NoError(t, err)
			require.NotNil(t, out)
			requireToolItemDrop(t, tc.dir, tc.field)
			ResetDropCounts()
		})
	}
}

// TestConvertedDropIgnoresNonToolItems 非宿主工具的 item 不归因（避免噪声）：
// message / function_call / reasoning 一律不产生 tool_item_* 键（流式 + 非流式）。
func TestConvertedDropIgnoresNonToolItems(t *testing.T) {
	items := `[{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"hi"}]},` +
		`{"type":"function_call","id":"f1","call_id":"c1","name":"x","arguments":"{}"},` +
		`{"type":"reasoning","id":"r1","summary":[]}]`

	for _, dir := range []domain.ProtocolConvert{domain.ProtocolConvertChatToResp, domain.ProtocolConvertMessToResp} {
		t.Run(string(dir), func(t *testing.T) {
			ResetDropCounts()
			_, err := ConvertResponse([]byte(respCompletedWithOutput(items)), dir)
			require.NoError(t, err)

			m := NewStreamMapper(dir)
			m.Map("response.output_item.done", []byte(`{"type":"response.output_item.done","item":{"type":"reasoning","id":"r1"}}`))
			m.Map("response.output_item.done", []byte(`{"type":"response.output_item.done","item":{"type":"message","id":"m1"}}`))
			m.Map("response.completed", []byte(respCompletedWithOutput(items)))
			m.Finish()

			for _, key := range []string{
				dropKey(dir, "tool_item_web_search_call"),
				dropKey(dir, "tool_item_file_search_call"),
				dropKey(dir, "tool_item_image_generation_call"),
			} {
				require.Zero(t, DropCounts()[key], "非宿主工具 item 不得归因（%s）", key)
			}
			ResetDropCounts()
		})
	}
}

// TestToolItemDropFieldsOnlyThree 归因表只登记三类（spec R4.8）。
func TestToolItemDropFieldsOnlyThree(t *testing.T) {
	require.Len(t, toolItemDropFields, 3)
	require.Equal(t, "tool_item_web_search_call", toolItemDropFields["web_search_call"])
	require.Equal(t, "tool_item_file_search_call", toolItemDropFields["file_search_call"])
	require.Equal(t, "tool_item_image_generation_call", toolItemDropFields["image_generation_call"])
	require.False(t, noteToolItemDrop(domain.ProtocolConvertChatToResp, "function_call"))
	require.False(t, noteToolItemDrop(domain.ProtocolConvertChatToResp, ""))
	ResetDropCounts()
}

// TestToolItemDropFieldsMatchDomainTypes A7 跨包类型集合一致（quality M-6）：
// 归因表键集合必须与 domain.HostedToolItemTypes **相等** —— 新增第四类时漏改
// 任一侧（proxy 计费分类 / 本归因表）都会红。
func TestToolItemDropFieldsMatchDomainTypes(t *testing.T) {
	require.Len(t, toolItemDropFields, len(domain.HostedToolItemTypes),
		"归因表键数必须等于 domain.HostedToolItemTypes（双向相等，不是包含）")
	for _, typ := range domain.HostedToolItemTypes {
		field, ok := toolItemDropFields[typ]
		require.True(t, ok, "归因表漏登记 domain 类型 %q", typ)
		require.Equal(t, "tool_item_"+typ, field)
	}
	for typ := range toolItemDropFields {
		require.Contains(t, domain.HostedToolItemTypes, typ,
			"归因表多出 domain 未登记的类型 %q", typ)
	}
}
