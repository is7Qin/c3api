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

const (
	protocolMetadataFrame = `{"type":"codex.response.metadata","headers":{}}`
	protocolTimingFrame   = `{"type":"responsesapi.websocket_timing"}`
)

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
	// 回退（后写胜），与 HTTP 分类器（scanResponsesFrameType 取首个裸 type）在 Completed 上不同。
	// 非法/歧义 JSON + 非规范上游才可达，登记为**已知有界分歧**而非假装等价。
	frameDuplicateTypeDeltaFirst     = []byte(`{"foo":1,"type":"response.output_text.delta","type":"response.completed"}`)
	frameDuplicateTypeCompletedFirst = []byte(`{"foo":1,"type":"response.completed","type":"response.output_text.delta"}`)
	// 结构帧（Lifecycle，spec ws-close-truth §3 D1）：只报告进度、不携带内容。
	// 五个长度桶各自的代表——queued(15) 与 failed 共桶、metadata(17)、
	// in_progress(20)、output_item.added(26，与主流 delta 共桶)、content_part.added(27)。
	frameInProgressData       = []byte(`{"type":"response.in_progress","response":{"id":"rsp_1","status":"in_progress"}}`)
	frameQueuedData           = []byte(`{"type":"response.queued","response":{"id":"rsp_1","status":"queued"}}`)
	frameMetadataData         = []byte(`{"type":"response.metadata","response":{"id":"rsp_1"}}`)
	frameOutputItemAddedData  = []byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"i1","type":"message","status":"in_progress"}}`)
	frameContentPartAddedData = []byte(`{"type":"response.content_part.added","item_id":"i1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`)
	// 26 桶但**非** added：content_part.done 与 output_text.done 携带最终文本 ⇒ Other
	// ⇒ 算内容（U3 的例外登记，必须逐项钉住）。
	frameContentPartDoneData = []byte(`{"type":"response.content_part.done","item_id":"i1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"hi"}}`)
	// 其余内容帧（Content 为真）：思考增量、函数参数增量、未知事件名。
	frameReasoningDeltaData = []byte(`{"type":"response.reasoning_text.delta","item_id":"i1","output_index":0,"delta":"think"}`)
	frameFuncArgsDeltaData  = []byte(`{"type":"response.function_call_arguments.delta","item_id":"i1","output_index":0,"delta":"{\"a\":"}`)
	frameUnknownTypeData    = []byte(`{"type":"response.future.unknown_event","x":1}`)
	frameTypeLaterDeltaData = []byte(`{"item_id":"msg_1","type":"response.output_text.delta","delta":"hi"}`)
	// A12a 半截帧逐字 fixture：截断点分别在 type 值之后 / type 值之内。
	frameHalfAfterTypeData = []byte(`{"type":"response.output_text.delta","delta":"hel`)
	frameHalfInTypeData    = []byte(`{"type":"response.output_text.del`)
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

// classifyResponsesData 只按裸 type 对照分类，不合并 SSE 事件名、空行门或 WS 专用事件。
func classifyResponsesData(data []byte) respFrameKind {
	return respFrameKindOf(responsesDataType(data))
}

// isResponsesCompleted 只认顶层 response.completed，不要求存在 usage。
func isResponsesCompleted(data []byte) bool {
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok || start >= len(data) || data[start] != '"' {
		return false
	}
	return bytes.Equal(data[start+1:end-1], completedTypeBytes)
}

// isResponsesCreated 单独扫描顶层 type，作为 response.created 的对照。
func isResponsesCreated(data []byte) bool {
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok || start >= len(data) || data[start] != '"' {
		return false
	}
	return bytes.Equal(data[start+1:end-1], createdTypeBytes)
}

// isResponsesTerminal 按 BASE 口径检查事件名或 data.type，并要求 SSE 结尾空行。
func isResponsesTerminal(ev sserelay.Event) bool {
	if !isResponsesTerminalType(ev.Event) {
		start, end, ok := scanKeyValue(ev.Data, typeKeyBytes)
		if !ok || start >= len(ev.Data) || ev.Data[start] != '"' {
			return false
		}
		if !isResponsesTerminalType(ev.Data[start+1 : end-1]) {
			return false
		}
	}
	// 半截末行（EOF 截断）即便 type 已完整也不得算作已终态：完整性看 Raw 的
	// 空行后缀（O(1)、零分配），不再对帧体做 json 校验。
	return endsWithBlankLine(ev.Raw)
}

// isResponsesTerminalType 事件名/type 值是否落在终态集合内（三种）。
func isResponsesTerminalType(name []byte) bool {
	return bytes.Equal(name, completedTypeBytes) ||
		bytes.Equal(name, failedTypeBytes) ||
		bytes.Equal(name, incompleteTypeBytes)
}

// --- BASE 谓词 oracle ---

// oracle* 是 oracle 自带的 type 字面量：**不复用**生产的 `*TypeBytes` 常量
// （A-M4）。生产常量一改（改值/改字节表示），oracle 会静默跟着改，等价性断言就
// 退化成同义反复。这里每个字面量单独声明一份（与 responses_frame_fastpath_test.go
// 的 `ref*` 同款），改哪边都不会顺手改到另一边。
var (
	oracleTypeKey        = []byte("type")
	oracleCreatedType    = []byte("response.created")
	oracleItemDoneType   = []byte("response.output_item.done")
	oracleCompletedType  = []byte("response.completed")
	oracleFailedType     = []byte("response.failed")
	oracleIncompleteType = []byte("response.incomplete")
	oracleQueuedType     = []byte("response.queued")
	oracleMetadataType   = []byte("response.metadata")
	oracleInProgressType = []byte("response.in_progress")
	oracleItemAddedType  = []byte("response.output_item.added")
	oraclePartAddedType  = []byte("response.content_part.added")
)

// baseItemDone 复现 BASE isResponsesItemDone，比的是 oracle 自带字面量。
func baseItemDone(data []byte) bool {
	start, end, ok := scanKeyValue(data, oracleTypeKey)
	if !ok || start >= len(data) || data[start] != '"' {
		return false
	}
	return bytes.Equal(data[start+1:end-1], oracleItemDoneType)
}

// baseKindOf 是**改后语义**（spec ws-close-truth §3 D1）的独立 type 分类口径
// （scanKeyValue 精确定位，不设空行门）——分类器快路/长度桶必须与它逐项等价。
//
// 独立性红线（spec §D1c，A-M4）：这里只用 scanKeyValue + bytes.Equal + **oracle
// 自带字面量**，**禁止**改成调用 classifyResponsesData / respFrameKindOf，也禁止
// 引用生产的 `*TypeBytes` 常量；否则「等价性断言」与「快路正确性」同时退化成
// 同义反复。映射必须与长度桶逐项一致：
//   - in_progress / queued / metadata / output_item.added / content_part.added → Lifecycle；
//   - codex.response.metadata / responsesapi.websocket_timing → Protocol；
//   - 无 type / 非字符串 type / 无闭引号 / 非 JSON（含 [DONE]）→ Unparsed。
func baseKindOf(data []byte) respFrameKind {
	start, end, ok := scanKeyValue(data, oracleTypeKey)
	if !ok || start >= len(data) || data[start] != '"' {
		return respFrameUnparsed
	}
	switch typ := data[start+1 : end-1]; {
	case bytes.Equal(typ, oracleCreatedType):
		return respFrameCreated
	case bytes.Equal(typ, oracleItemDoneType):
		return respFrameItemDone
	case bytes.Equal(typ, oracleCompletedType):
		return respFrameCompleted
	case bytes.Equal(typ, oracleFailedType):
		return respFrameFailed
	case bytes.Equal(typ, oracleIncompleteType):
		return respFrameIncomplete
	case bytes.Equal(typ, []byte("codex.response.metadata")), bytes.Equal(typ, []byte("responsesapi.websocket_timing")):
		return respFrameProtocol
	case bytes.Equal(typ, oracleQueuedType),
		bytes.Equal(typ, oracleMetadataType),
		bytes.Equal(typ, oracleInProgressType),
		bytes.Equal(typ, oracleItemAddedType),
		bytes.Equal(typ, oraclePartAddedType):
		return respFrameLifecycle
	}
	return respFrameOther
}

// baseContent 是 Content 判据的独立口径：**源** kind（空行门之前）为 Other 或
// ItemDone ⇒ 已交付内容。未知字符串 type 落 Other ⇒ 算内容（fail-safe 方向）。
func baseContent(data []byte) bool {
	k := baseKindOf(data)
	return k == respFrameOther || k == respFrameItemDone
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
//   - 裸 data 测试投影 ⇔ BASE type 分类（无空行语义）。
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
		// 结构帧（Lifecycle）与内容帧的完整语料（spec ws-close-truth §3 D1 / §D1c）：
		// 两种帧都**不**携带内容，但长度桶不同（15 与 failed 共桶、26 与主流 delta
		// 共桶）——它们必须逐一走这条逐项等价断言，否则桶冲突不会被覆盖。
		{name: "lifecycle in_progress", ev: dataOnlyFrame(frameInProgressData)},
		{name: "lifecycle queued（15 桶与 failed 共桶）", ev: dataOnlyFrame(frameQueuedData)},
		{name: "lifecycle metadata", ev: dataOnlyFrame(frameMetadataData)},
		{name: "lifecycle output_item.added（26 桶判别字节）", ev: dataOnlyFrame(frameOutputItemAddedData)},
		{name: "lifecycle content_part.added", ev: dataOnlyFrame(frameContentPartAddedData)},
		{name: "内容帧 content_part.done（26 桶落 Other）", ev: dataOnlyFrame(frameContentPartDoneData)},
		{name: "内容帧 reasoning_text.delta", ev: dataOnlyFrame(frameReasoningDeltaData)},
		{name: "内容帧 function_call_arguments.delta", ev: dataOnlyFrame(frameFuncArgsDeltaData)},
		{name: "内容帧 未知字符串 type", ev: dataOnlyFrame(frameUnknownTypeData)},
		{name: "内容帧 delta（type 非首键，回退分支）", ev: dataOnlyFrame(frameTypeLaterDeltaData)},
		{name: "lifecycle 具名 in_progress", ev: namedFrame("response.in_progress", frameInProgressData)},
		{name: "截断 lifecycle（末帧无空行）", ev: truncatedFrame("response.in_progress", frameInProgressData)},
		// A12a 半截帧逐字 fixture：截断点在 type 值**之后** ⇒ 内容；在 type 值
		// **之内** ⇒ Unparsed ⇒ 不算内容。
		{name: "半截帧（type 值之后）", ev: truncatedFrame("response.output_text.delta", frameHalfAfterTypeData)},
		{name: "半截帧（type 值之内）", ev: truncatedFrame("", frameHalfInTypeData)},
		{name: "半截帧 data-only（type 值之内）", ev: dataOnlyFrame(frameHalfInTypeData)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := classifyResponsesFrame(tc.ev)
			rawKind := classifyResponsesData(tc.ev.Data) // 裸 type，无空行门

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

			// Content = 源 kind 的交付判据，**门前**派生（spec ws-close-truth §3 D1）：
			// 与空行门无关，所以截断的内容帧仍算内容、截断的结构帧仍不算。
			require.Equal(t, baseContent(tc.ev.Data), info.Content,
				"Content 必须由门前源 kind 派生（空行门不参与）")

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

// TestResponsesFrameContentTruthTable A12/A12a 的 Content 判据表（逐项确定值）：
// **为真** = 携带真实内容（含「未知字符串 type」这一 fail-safe 方向）；**为假** =
// 结构帧（只报进度）、终态帧、以及没解析出字符串 type 的载荷。
func TestResponsesFrameContentTruthTable(t *testing.T) {
	cases := []struct {
		name string
		ev   sserelay.Event
		want bool
	}{
		// 为真。
		{"output_text.delta（快路）", namedFrame("response.output_text.delta", frameDeltaData), true},
		{"output_text.delta（type 非首键，回退）", dataOnlyFrame(frameTypeLaterDeltaData), true},
		{"reasoning_text.delta", dataOnlyFrame(frameReasoningDeltaData), true},
		{"function_call_arguments.delta", dataOnlyFrame(frameFuncArgsDeltaData), true},
		{"output_item.done", dataOnlyFrame(frameDoneData), true},
		{"content_part.done（26 桶落 Other）", dataOnlyFrame(frameContentPartDoneData), true},
		{"未知字符串 type（fail-safe：算内容）", dataOnlyFrame(frameUnknownTypeData), true},
		{"rate limits", dataOnlyFrame([]byte(`{"type":"codex.rate_limits"}`)), true},
		{"case sensitive", dataOnlyFrame([]byte(`{"type":"Codex.response.metadata"}`)), true},
		{"near timing", dataOnlyFrame([]byte(`{"type":"responsesapi.websocket_timing.extra"}`)), true},
		{"empty delta", dataOnlyFrame([]byte(`{"type":"response.output_text.delta","delta":""}`)), true},
		{"HTTP literal selector", dataOnlyFrame([]byte(`{"type":"codex.response.metadat\u0061"}`)), true},
		{"半截帧但 type 值已完整", truncatedFrame("response.output_text.delta", frameHalfAfterTypeData), true},
		// 为假：结构帧。
		{"created", namedFrame("response.created", frameCreatedData), false},
		{"in_progress", dataOnlyFrame(frameInProgressData), false},
		{"queued", dataOnlyFrame(frameQueuedData), false},
		{"metadata", dataOnlyFrame(frameMetadataData), false},
		{"codex metadata", dataOnlyFrame([]byte(protocolMetadataFrame)), false},
		{"websocket timing", dataOnlyFrame([]byte(protocolTimingFrame)), false},
		{"output_item.added", dataOnlyFrame(frameOutputItemAddedData), false},
		{"content_part.added", dataOnlyFrame(frameContentPartAddedData), false},
		// 为假：终态帧（它们本身不携带内容）。
		{"completed", dataOnlyFrame(frameCompletedData), false},
		{"failed", dataOnlyFrame(frameFailedData), false},
		{"incomplete", dataOnlyFrame(frameIncompleteData), false},
		// 为假：没解析出字符串 type。
		{"[DONE]", dataOnlyFrame([]byte("[DONE]")), false},
		{"空对象", dataOnlyFrame([]byte("{}")), false},
		{"非 JSON", dataOnlyFrame([]byte("not-json")), false},
		{"type 非字符串", dataOnlyFrame([]byte(`{"type":123}`)), false},
		{"半截帧（截断点在 type 值之内）", truncatedFrame("", frameHalfInTypeData), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := classifyResponsesFrame(tc.ev)
			require.Equal(t, tc.want, info.Content, "Content 判据（门前源 kind）")
			// 独立口径同向：谁都不许把 Content 写成 Kind 的门后投影。
			require.Equal(t, baseContent(tc.ev.Data), info.Content, "与独立 oracle 一致")
			require.Equal(t, baseKindOf(tc.ev.Data) == respFrameProtocol, info.Protocol)
		})
	}
}

func TestResponsesProtocolPreludeSelectors(t *testing.T) {
	for _, data := range [][]byte{
		[]byte(`{"ty\u0070e":"codex.response.metadata"}`),
		[]byte(`{"type":"responsesapi.websocket_\u0074iming"}`),
	} {
		require.Equal(t, respFrameProtocol, classifyResponsesWSData(data))
		require.False(t, classifyResponsesFrame(dataOnlyFrame(data)).Protocol, "HTTP selector stays literal")
	}
	for _, frame := range []string{protocolMetadataFrame, protocolTimingFrame} {
		data := []byte(frame)
		require.Equal(t, respFrameProtocol, classifyResponsesWSData(data))
		info := classifyResponsesFrame(truncatedFrame("", data))
		require.True(t, info.Protocol)
		require.False(t, info.Content)
		require.Equal(t, respFrameOther, info.Kind)
		for _, name := range []string{"error", "response.failed", "response.rejected"} {
			info := classifyResponsesFrame(namedFrame(name, data))
			require.True(t, info.FailureEvent)
			require.Equal(t, name == "error", info.ErrorEvent)
			require.Equal(t, name == "response.failed", info.Terminal)
			require.Equal(t, name == "response.rejected", info.Rejected)
		}
	}
}

// EOF without a blank line widens only the SDK candidate, not replay, risk,
// delivery, counting or billing.
func TestClassifyResponsesFrameDecodedDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   sserelay.Event
		err  bool
	}{
		{"escaped delta key", dataOnlyFrame([]byte(`{"ty\u0070e":"response.output_text.delta","delta":"ok"}`)), false},
		{"escaped terminal value", dataOnlyFrame([]byte(`{"type":"response.complet\u0065d"}`)), false},
		{"named only", namedFrame("response.completed", []byte(`{"response":{"id":"ok"}}`)), false},
		{"named delta without type", namedFrame("response.output_text.delta", []byte(`{"delta":"ok"}`)), false},
		{"error event with delta", namedFrame("Error", frameDeltaData), true},
		{"literal after escaped", dataOnlyFrame([]byte(`{"ty\u0070e":"error","type":"response.completed"}`)), false},
		{"literal before escaped", dataOnlyFrame([]byte(`{"id":1,"type":"response.output_text.delta","ty\u0070e":"error"}`)), false},
		{"escaped key", dataOnlyFrame([]byte(`{"error":{},"ty\u0070e":"error"}`)), true},
		{"escaped value", dataOnlyFrame([]byte(`{"type":"\u0065\u0072\u0072\u006f\u0072","error":{}}`)), true},
		{"escaped lookalike", dataOnlyFrame([]byte(`{"type":"er\u0072or_extra","error":{}}`)), false},
		{"escaped key lookalike", dataOnlyFrame([]byte(`{"ty\u0070e":"response.in_progress","error":{}}`)), false},
		{"bare", dataOnlyFrame([]byte(`{"er\u0072or":{}}`)), true},
		{"non-object", dataOnlyFrame([]byte(`{"error":null}`)), false},
		{"truncated", truncatedFrame("", []byte(`{"ty\u0070e":"error"}`)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := referenceFrameInfo(tc.ev)
			want.ErrorEvent = tc.err
			want.FailureEvent = tc.err || tc.name == "truncated"
			require.Equal(t, want, classifyResponsesFrame(tc.ev))
			require.Zero(t, testing.AllocsPerRun(100, func() { _ = classifyResponsesFrame(tc.ev) }))
		})
	}
}

func TestClassifyResponsesFrameRejected(t *testing.T) {
	for _, ev := range []sserelay.Event{
		dataOnlyFrame([]byte(`{"type":"response.rej\u0065cted"}`)),
		truncatedFrame("", []byte(`{"ty\u0070e":"response.rejected"}`)),
		namedFrame("response.rejected", []byte(`{"response":{}}`)),
	} {
		want := referenceFrameInfo(ev)
		want.FailureEvent = true
		want.Rejected = len(ev.Event) != 0 // preserve the literal-only risk gate
		require.Equal(t, want, classifyResponsesFrame(ev))
		require.Zero(t, testing.AllocsPerRun(100, func() { _ = classifyResponsesFrame(ev) }))
	}
}

// --- B3 零分配：分类器每条分支 ---
// TestClassifyResponsesFrameZeroAlloc 快路（具名/data-only）/ 回退（type 非首键）/
// 空行门早退 / event 名终态四分支（+ 裸 data 测试投影）都必须 AllocsPerRun==0。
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
		// spec ws-close-truth §3 D1b：新增的 Lifecycle / Unparsed 分支与 26 桶判别
		// 字节都必须零分配（26 桶里主流 delta 走判别字节早退，不付 memequal）。
		{"protocol metadata", dataOnlyFrame([]byte(protocolMetadataFrame))},
		{"protocol timing", dataOnlyFrame([]byte(protocolTimingFrame))},
		{"lifecycle in_progress", dataOnlyFrame(frameInProgressData)},
		{"lifecycle queued", dataOnlyFrame(frameQueuedData)},
		{"lifecycle output_item.added（26 桶命中）", dataOnlyFrame(frameOutputItemAddedData)},
		{"26 桶主流 delta（判别字节早退）", dataOnlyFrame(frameDeltaData)},
		{"unparsed 半截帧", dataOnlyFrame(frameHalfInTypeData)},
		{"lifecycle 截断末帧（门按需执行）", truncatedFrame("response.in_progress", frameInProgressData)},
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

// BenchmarkClassifyResponsesFrame 每帧分类成本。目标量级：普通 delta
// 帧 ≈10 ns/帧（旧实现 2–4 次 scanKeyValue，≈50–105 ns）。零分配。
func BenchmarkClassifyResponsesFrame(b *testing.B) {
	// Large successful frames expose a second traversal after a literal type miss.
	delta := `"delta":"` + string(bytes.Repeat([]byte("x"), 64<<10)) + `"}`
	cases := []struct {
		name string
		ev   sserelay.Event
	}{
		{"delta_named", namedFrame("response.output_text.delta", frameDeltaData)},
		{"delta_data_only", dataOnlyFrame(frameDeltaData)},
		{"delta_later_type", dataOnlyFrame([]byte(`{"id":1,"type":"response.output_text.delta",` + delta))},
		{"delta_escaped_key", dataOnlyFrame([]byte(`{"ty\u0070e":"response.output_text.delta",` + delta))},
		{"delta_named_no_type", namedFrame("response.output_text.delta", []byte(`{`+delta))},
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
