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
	// 重复 type 键病态帧（Minor-2）：type 非首键 ⇒ BASE EventName() 走 json.Unmarshal
	// 回退（后写胜），与分类器/计数口径（scanKeyValue 首写胜）在 Completed 上不同。
	// 非法/歧义 JSON + 非规范上游才可达，登记为**已知有界分歧**而非假装等价。
	frameDuplicateTypeDeltaFirst     = []byte(`{"foo":1,"type":"response.output_text.delta","type":"response.completed"}`)
	frameDuplicateTypeCompletedFirst = []byte(`{"foo":1,"type":"response.completed","type":"response.output_text.delta"}`)
)

// frameCompletedDivergence 登记「已知有界分歧」语料两侧的**确定值**：重复 type 键 +
// data-only + type 非首键时，BASE 的 EventName() 走 json.Unmarshal 回退（后写胜），
// 分类器 Completed 走 data 首键（与 BASE isResponsesCompleted 同口径）。两侧各自
// 钉死确定值；禁止用「EventName ∨ isResponsesCompleted」的并集 oracle 把分歧藏起来
// （该并集在反向帧上恰好两边都 true，区分力为零）。
type frameCompletedDivergence struct {
	baseEventName string // BASE EventName() 的确定值（json 后写胜）
	completed     bool   // 分类器 Completed 的确定值（data 首键，usage 嗅探口径）
}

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
//     （usage 口径，**不**吃空行门——截断末帧 token 照计）；唯一例外是重复 type
//     键病态帧：两侧语义本就不同（已知有界分歧，Minor-2），这些行用
//     frameCompletedDivergence 显式断言各自确定值，不套并集 oracle；
//   - WS 裸 data 版 ⇔ BASE type 分类（无空行语义）。
func TestClassifyResponsesFrameEquivalence(t *testing.T) {
	cases := []struct {
		name string
		ev   sserelay.Event
		// knownDivergence 仅重复 type 键病态帧使用：该形态 BASE EventName()
		// （json 回退后写胜）与分类器（data 首键）结论不同，显式登记双方确定值。
		knownDivergence *frameCompletedDivergence
	}{
		{name: "具名 created", ev: namedFrame("response.created", frameCreatedData)},
		{name: "data-only created", ev: dataOnlyFrame(frameCreatedData)},
		{name: "具名 delta", ev: namedFrame("response.output_text.delta", frameDeltaData)},
		{name: "data-only delta", ev: dataOnlyFrame(frameDeltaData)},
		{name: "具名 item.done", ev: namedFrame("response.output_item.done", frameDoneData)},
		{name: "data-only item.done", ev: dataOnlyFrame(frameDoneData)},
		{name: "具名 completed", ev: namedFrame("response.completed", frameCompletedData)},
		{name: "data-only completed", ev: dataOnlyFrame(frameCompletedData)},
		{name: "具名 failed", ev: namedFrame("response.failed", frameFailedData)},
		{name: "data-only failed", ev: dataOnlyFrame(frameFailedData)},
		{name: "具名 incomplete", ev: namedFrame("response.incomplete", frameIncompleteData)},
		{name: "data-only incomplete", ev: dataOnlyFrame(frameIncompleteData)},
		{name: "type 非首键（多行 data）created", ev: dataOnlyFrame(frameTypeLaterData)},
		{name: "type 非首键 completed", ev: dataOnlyFrame(frameTypeCompletedData)},
		// 已知有界分歧（Minor-2）：重复 type 键病态帧。计数口径以 data **首键**为准
		// （与 BASE isResponsesCompleted/isResponsesCreated 一致）；BASE 生产 usage 门
		// 走 EventName()——data-only 帧缺 event: 行且 type 非首键 ⇒ json.Unmarshal
		// 回退后写胜，结论与分类器（首写胜）不同。该形态仅由非法/歧义 JSON + 非规范
		// 上游产生，真实 OpenAI 族 wire 不可达；方向只影响 token 用量采集（不影响工具
		// 计数/金额）。两侧语义无法同时满足（分类器零分配，不能走 EventName 的 json
		// 回退），故把「Kind/计数一致 + 双方 Completed 确定值」分别钉死并在断言里
		// 显式要求分歧仍存在——测试必须红得起，不许把分歧藏进并集 oracle。
		{
			name:            "重复 type 键（首 delta 尾 completed，type 非首键）",
			ev:              dataOnlyFrame(frameDuplicateTypeDeltaFirst),
			knownDivergence: &frameCompletedDivergence{baseEventName: "response.completed", completed: false},
		},
		{
			name:            "重复 type 键（首 completed 尾 delta，type 非首键）",
			ev:              dataOnlyFrame(frameDuplicateTypeCompletedFirst),
			knownDivergence: &frameCompletedDivergence{baseEventName: "response.output_text.delta", completed: true},
		},
		{name: "CRLF 空行 completed", ev: crlfFrame("response.completed", frameCompletedData)},
		// event 名与 data.type 不一致：计数口径以 data 为准（R7.1），Completed/
		// Terminal 保留 BASE「event 名优先」。
		{name: "event 名 completed 但 data 是 delta", ev: namedFrame("response.completed", frameDeltaData)},
		{name: "event 名 failed 但 data 是 delta", ev: namedFrame("response.failed", frameDeltaData)},
		// 截断末帧（Raw 无结尾空行）：calls 不计、不算终态，但 token 口径仍 completed。
		{name: "截断 completed（具名）", ev: truncatedFrame("response.completed", frameCompletedData)},
		{name: "截断 completed（data-only）", ev: truncatedFrame("", frameCompletedData)},
		{name: "截断 created", ev: truncatedFrame("response.created", frameCreatedData)},
		// output:null（A1 的输入形态）：仍是 completed 帧，只是 output 非数组。
		{name: "completed output:null", ev: dataOnlyFrame(frameCompletedData)},
		// 非法/边界载荷：一律 Other、无终态、无 usage。
		{name: "空 data", ev: sserelay.Event{Raw: []byte("data: \n\n"), Data: nil}},
		{name: "非 JSON", ev: dataOnlyFrame([]byte("not-json"))},
		{name: "[DONE]", ev: dataOnlyFrame([]byte("[DONE]"))},
		{name: "空对象", ev: dataOnlyFrame([]byte("{}"))},
		{name: "type 非字符串", ev: dataOnlyFrame([]byte(`{"type":123}`))},
		{name: "type null", ev: dataOnlyFrame([]byte(`{"type":null}`))},
		{name: "type 非首键无非字符串", ev: dataOnlyFrame([]byte(`{"id":"r","type":7}`))},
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
			if tc.knownDivergence != nil {
				// 已知有界分歧（Minor-2）：仅重复 type 键病态帧。两侧各自确定值
				// 分别钉死——BASE EventName()（json 后写胜）与分类器 Completed
				// （data 首键首写胜）本就不等价，用并集 oracle 反而会把反向帧的
				// 分歧藏起来。必须仍能观察到分歧，否则该登记已失效应删除。
				require.Equal(t, tc.knownDivergence.baseEventName, string(tc.ev.EventName()),
					"BASE EventName() 的确定值（data-only + type 非首键 ⇒ json 回退后写胜）")
				require.Equal(t, tc.knownDivergence.completed, info.Completed,
					"分类器 Completed 的确定值（data 首键，usage 嗅探口径）")
				require.NotEqual(t, tc.knownDivergence.baseEventName == "response.completed", info.Completed,
					"该语料必须仍体现有界分歧（BASE EventName ⇔ 分类器结论不同）；若两侧收敛，删除本登记")
				return
			}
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

// --- B3 基准：车道级 before/after 每帧成本（spec §4.10 「验收不得省略」的车道级） ---

// BenchmarkFrameClassificationLane 模拟**车道级**每帧成本（生产热路径主体 = 具名
// delta 帧）：
//
//	before：BASE 逐消费者各扫一遍 type —— isResponsesTerminal（终态观测）+
//	        isResponsesCompleted（usage 门）+ isResponsesCreated（翻轮边界）+
//	        baseItemDone（output_item.done 计数 oracle，测试内逐字复制）共四次独立判据；
//	after：classifyResponsesFrame 一次分类后按 Kind/Completed/Terminal 分发（生产
//	        形态：counts.onFrame(info.Kind) + info.Terminal + info.Completed 三消费者
//	        共享同一事实）。
//
// 两路均零分配（-benchmem 应输出 0 B/op、0 allocs/op；分类器/谓词的 AllocsPerRun==0
// 由 TestClassifyResponsesFrameZeroAlloc 硬钉住）。此基准是 spec 要求的车道级
// before/after 入仓证据（此前只有 scratch 数字，见 adjudicate-quality-r2 Minor-5）。
func BenchmarkFrameClassificationLane(b *testing.B) {
	ev := namedFrame("response.output_text.delta", frameDeltaData)

	// 热路径主体帧（delta）不作为任何终态/usage/翻轮/计数命中，observed 恒 0；
	// 用循环外断言消费结果，防死代码消除且不污染计时。
	b.Run("before_predicates", func(b *testing.B) {
		b.ReportAllocs()
		observed := 0
		for b.Loop() {
			terminal := isResponsesTerminal(ev)
			completed := isResponsesCompleted(ev.Data)
			created := isResponsesCreated(ev.Data)
			itemDone := baseItemDone(ev.Data)
			if terminal || completed || created || itemDone {
				observed++
			}
		}
		if observed != 0 {
			b.Fatalf("delta 帧不应命中任何谓词：%d", observed)
		}
	})

	b.Run("after_classified", func(b *testing.B) {
		b.ReportAllocs()
		observed := 0
		for b.Loop() {
			info := classifyResponsesFrame(ev)
			switch info.Kind {
			case respFrameItemDone, respFrameCompleted:
				observed++
			}
			if info.Terminal || info.Completed {
				observed++
			}
		}
		if observed != 0 {
			b.Fatalf("delta 帧不应命中任何分类分支：%d", observed)
		}
	})
}
