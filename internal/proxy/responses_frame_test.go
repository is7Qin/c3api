// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 帧分类器（spec 2026-11-29 hosted-tool-call-billing §4.10）的等价性/零分配/基准。
//
// 等价性 oracle：BASE 的逐谓词实现（isResponsesCompleted / isResponsesCreated /
// isResponsesTerminal）+ 已删除的 isResponsesItemDone 的逐字复制（baseItemDone）。
// 分类器是生产唯一实现，测试保留旧判据只为逐项对照。

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- fixtures ---

// 普通增量帧（计数/分类的主体；热路径快路命中但 type 不在关心集合内）。
var (
	frameDeltaData      = []byte(`{"type":"response.output_text.delta","delta":"hello world","item_id":"msg_1","output_index":0}`)
	frameDoneData       = []byte(`{"type":"response.output_item.done","output_index":0,"item":{"type":"web_search_call","id":"w1","status":"completed"}}`)
	frameCompletedData  = []byte(`{"type":"response.completed","response":{"id":"rsp_1","status":"completed","output":null,"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`)
	frameFailedData     = []byte(`{"type":"response.failed","response":{"id":"rsp_1","status":"failed"}}`)
	frameIncompleteData = []byte(`{"type":"response.incomplete","response":{"id":"rsp_1","status":"incomplete"}}`)
	frameCreatedData    = []byte(`{"type":"response.created","response":{"id":"rsp_1","model":"gpt-4o"}}`)
	// type 非首键（回退分支；也是多行 data 的载荷）。
	frameTypeLaterData     = []byte("{\"id\":\"rsp_1\",\n \"type\":\"response.created\",\"response\":{\"id\":\"rsp_1\"}}")
	frameTypeCompletedData = []byte(`{"response":{"id":"rsp_1","output":[]},"type":"response.completed","id":"rsp_1"}`)
)

// namedFrame 具名 SSE 帧（event: 行 + data 行 + 结尾空行）。
func namedFrame(name string, data []byte) sserelay.Event {
	raw := append([]byte("event: "+name+"\ndata: "), data...)
	raw = append(raw, '\n', '\n')
	return sserelay.Event{Event: []byte(name), Data: data, Raw: raw}
}

// dataOnlyFrame data-only 帧（缺 event: 行，非规范上游；EventName 会按 data.type 推断）。
func dataOnlyFrame(data []byte) sserelay.Event {
	raw := append([]byte("data: "), data...)
	raw = append(raw, '\n', '\n')
	return sserelay.Event{Data: data, Raw: raw}
}

// truncatedFrame EOF 残帧：data 已完整但 Raw **没有**结尾空行（relay 把半截末行也派发）。
func truncatedFrame(name string, data []byte) sserelay.Event {
	raw := append([]byte("data: "), data...)
	return sserelay.Event{Event: []byte(name), Data: data, Raw: raw}
}

// crlfFrame 空行以 CRLF 收尾（endsWithBlankLine 的第二种区分性后缀）。
func crlfFrame(name string, data []byte) sserelay.Event {
	raw := append([]byte("event: "+name+"\r\ndata: "), data...)
	raw = append(raw, '\r', '\n', '\r', '\n')
	return sserelay.Event{Event: []byte(name), Data: data, Raw: raw}
}

// --- BASE 谓词 oracle ---

// baseItemDone 是已删除的 BASE isResponsesItemDone 的逐字复制（等价性对照用；
// 生产侧只有 classifyResponsesData 一份实现）。
func baseItemDone(data []byte) bool {
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok || start >= len(data) || data[start] != '"' {
		return false
	}
	return bytes.Equal(data[start+1:end-1], outputItemDoneTypeBytes)
}

// baseKindOf 是 BASE 的 type 分类口径（scanKeyValue 精确定位，不设空行门）——
// 分类器快路必须与它逐项等价。
func baseKindOf(data []byte) respFrameKind {
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok || start >= len(data) || data[start] != '"' {
		return respFrameOther
	}
	switch typ := data[start+1 : end-1]; {
	case bytes.Equal(typ, createdTypeBytes):
		return respFrameCreated
	case bytes.Equal(typ, outputItemDoneTypeBytes):
		return respFrameItemDone
	case bytes.Equal(typ, completedTypeBytes):
		return respFrameCompleted
	case bytes.Equal(typ, failedTypeBytes):
		return respFrameFailed
	case bytes.Equal(typ, incompleteTypeBytes):
		return respFrameIncomplete
	}
	return respFrameOther
}

// --- B3 等价性：分类器 ⇔ BASE 谓词（逐项） ---

// TestClassifyResponsesFrameEquivalence 语料矩阵逐项断言：
//   - Kind ⇔ BASE type 分类（且与 isResponsesCompleted/isResponsesCreated/
//     baseItemDone 一一对应；空行门让截断帧一律 Other）；
//   - Terminal ⇔ isResponsesTerminal（event 名优先 + data.type 回退 + 空行门）；
//   - Completed ⇔ ev.EventName()=="response.completed" || isResponsesCompleted(data)
//     （usage 口径，**不**吃空行门——截断末帧 token 照计）；
//   - WS 裸 data 版 ⇔ BASE type 分类（无空行语义）。
func TestClassifyResponsesFrameEquivalence(t *testing.T) {
	cases := []struct {
		name string
		ev   sserelay.Event
	}{
		{"具名 created", namedFrame("response.created", frameCreatedData)},
		{"data-only created", dataOnlyFrame(frameCreatedData)},
		{"具名 delta", namedFrame("response.output_text.delta", frameDeltaData)},
		{"data-only delta", dataOnlyFrame(frameDeltaData)},
		{"具名 item.done", namedFrame("response.output_item.done", frameDoneData)},
		{"data-only item.done", dataOnlyFrame(frameDoneData)},
		{"具名 completed", namedFrame("response.completed", frameCompletedData)},
		{"data-only completed", dataOnlyFrame(frameCompletedData)},
		{"具名 failed", namedFrame("response.failed", frameFailedData)},
		{"data-only failed", dataOnlyFrame(frameFailedData)},
		{"具名 incomplete", namedFrame("response.incomplete", frameIncompleteData)},
		{"data-only incomplete", dataOnlyFrame(frameIncompleteData)},
		{"type 非首键（多行 data）created", dataOnlyFrame(frameTypeLaterData)},
		{"type 非首键 completed", dataOnlyFrame(frameTypeCompletedData)},
		{"CRLF 空行 completed", crlfFrame("response.completed", frameCompletedData)},
		// event 名与 data.type 不一致：计数口径以 data 为准（R7.1），Completed/
		// Terminal 保留 BASE「event 名优先」。
		{"event 名 completed 但 data 是 delta", namedFrame("response.completed", frameDeltaData)},
		{"event 名 failed 但 data 是 delta", namedFrame("response.failed", frameDeltaData)},
		// 截断末帧（Raw 无结尾空行）：calls 不计、不算终态，但 token 口径仍 completed。
		{"截断 completed（具名）", truncatedFrame("response.completed", frameCompletedData)},
		{"截断 completed（data-only）", truncatedFrame("", frameCompletedData)},
		{"截断 created", truncatedFrame("response.created", frameCreatedData)},
		// output:null（A1 的输入形态）：仍是 completed 帧，只是 output 非数组。
		{"completed output:null", dataOnlyFrame(frameCompletedData)},
		// 非法/边界载荷：一律 Other、无终态、无 usage。
		{"空 data", sserelay.Event{Raw: []byte("data: \n\n"), Data: nil}},
		{"非 JSON", dataOnlyFrame([]byte("not-json"))},
		{"[DONE]", dataOnlyFrame([]byte("[DONE]"))},
		{"空对象", dataOnlyFrame([]byte("{}"))},
		{"type 非字符串", dataOnlyFrame([]byte(`{"type":123}`))},
		{"type null", dataOnlyFrame([]byte(`{"type":null}`))},
		{"type 非首键无非字符串", dataOnlyFrame([]byte(`{"id":"r","type":7}`))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := classifyResponsesFrame(tc.ev)
			rawKind := classifyResponsesData(tc.ev.Data) // 无空行门（WS 语义/分类源）

			// 源分类 ⇔ BASE type 分类；且与 BASE 三个保留谓词/一个删除谓词逐项一致。
			require.Equal(t, baseKindOf(tc.ev.Data), rawKind,
				"classifyResponsesData 必须与 BASE type 分类等价")
			require.Equal(t, isResponsesCompleted(tc.ev.Data), rawKind == respFrameCompleted,
				"completed ⇔ isResponsesCompleted")
			require.Equal(t, isResponsesCreated(tc.ev.Data), rawKind == respFrameCreated,
				"created ⇔ isResponsesCreated")
			require.Equal(t, baseItemDone(tc.ev.Data), rawKind == respFrameItemDone,
				"item.done ⇔ BASE isResponsesItemDone")

			// Kind = 源分类 + 空行门（截断末帧一律 Other：calls 不计）。
			wantKind := baseKindOf(tc.ev.Data)
			if !endsWithBlankLine(tc.ev.Raw) {
				wantKind = respFrameOther
			}
			require.Equal(t, wantKind, info.Kind, "Kind 必须与 BASE type 分类（含空行门）等价")

			// Terminal = BASE isResponsesTerminal（event 名优先/data.type 回退 + 空行门）。
			require.Equal(t, isResponsesTerminal(tc.ev), info.Terminal,
				"Terminal 必须与 isResponsesTerminal 等价")

			// Completed = usage 嗅探口径（event 名或 data.type；**不吃空行门**）。
			wantCompleted := bytes.Equal(tc.ev.EventName(), []byte("response.completed")) ||
				isResponsesCompleted(tc.ev.Data)
			require.Equal(t, wantCompleted, info.Completed,
				"Completed 必须与 BASE usage 门等价（截断末帧 token 照计）")
		})
	}
}

// --- B3 零分配：分类器每条分支 ---

// TestClassifyResponsesFrameZeroAlloc 快路（具名/data-only）/ 回退（type 非首键）/
// 空行门早退 / event 名终态四分支（+ WS 裸 data 版回退）都必须 AllocsPerRun==0。
func TestClassifyResponsesFrameZeroAlloc(t *testing.T) {
	cases := []struct {
		name string
		ev   sserelay.Event
	}{
		{"快路 delta 具名", namedFrame("response.output_text.delta", frameDeltaData)},
		{"快路 delta data-only", dataOnlyFrame(frameDeltaData)},
		{"快路 completed", dataOnlyFrame(frameCompletedData)},
		{"回退 type 非首键", dataOnlyFrame(frameTypeLaterData)},
		{"回退 type 非首键 completed", dataOnlyFrame(frameTypeCompletedData)},
		{"空行门早退（截断 completed）", truncatedFrame("response.completed", frameCompletedData)},
		{"event 名终态（data 非终态）", namedFrame("response.failed", frameDeltaData)},
		{"非法载荷", dataOnlyFrame([]byte("not-json"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Zero(t, testing.AllocsPerRun(100, func() { _ = classifyResponsesFrame(tc.ev) }),
				"classifyResponsesFrame 必须零分配（spec §4.10）")
			require.Zero(t, testing.AllocsPerRun(100, func() { _ = classifyResponsesData(tc.ev.Data) }),
				"classifyResponsesData 必须零分配")
		})
	}
}

// --- B3 基准：delta 具名 / delta data-only / completed / item.done ---

// BenchmarkClassifyResponsesFrame 每帧分类成本（四个子基准）。目标量级：普通 delta
// 帧 ≈10 ns/帧（旧实现 2–4 次 scanKeyValue，≈50–105 ns）。零分配。
func BenchmarkClassifyResponsesFrame(b *testing.B) {
	cases := []struct {
		name string
		ev   sserelay.Event
	}{
		{"delta_named", namedFrame("response.output_text.delta", frameDeltaData)},
		{"delta_data_only", dataOnlyFrame(frameDeltaData)},
		{"completed", dataOnlyFrame(frameCompletedData)},
		{"item_done", dataOnlyFrame(frameDoneData)},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				info := classifyResponsesFrame(tc.ev)
				if info.Kind == 0xFF { // 防死代码消除，恒 false（Kind 是 uint8 非 0xFF）
					b.Fatal("unreachable")
				}
			}
		})
	}
}
