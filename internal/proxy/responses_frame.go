// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"

	"github.com/is7qin/c3api/pkg/sserelay"
)

// Responses 帧分类（spec 2026-11-29 hosted-tool-call-billing §4.10 性能精化 v8）。
//
// 第一性原理：车道的所有消费者要的是同一个事实——**帧的种类**（created /
// output_item.done / completed / failed / incomplete / 其它）。旧实现里每帧被
// 反复从 JSON 里扫描同一个 type 键：Responses HTTP 2 次、Codex 直连 3 次 + 每帧
// 一次 usage 嗅探、WS up-loop 3 次。这里把它收成**唯一一次分类**，四个车道
// （caller_responses / codex_responses_http / caller_converted / ws_relay）
// 都只调本文件；禁止在各车道复制 type 判据。
//
// 判据分层（全部零分配、可内联）：
//  1. wire 快路：OpenAI 族约定 type 恒首键，data 以 `{"type":"` 开头 ⇒ 直接比
//     字面量（不解析）；快路无法判定时回退；
//  2. 回退：scanKeyValue 精确定位 type（type 非首键 / 多行 data / 顶层前有空白）；
//  3. 空行门：截断末帧（ev.Raw 无结尾空行）不计 calls、不算终态（R7.3/Q9）——
//     但 **usage 的 Completed 不设门**：token 照计（#35：截断 completed 帧 token
//     计入、calls 不计），故 Completed 在门之前计算。
//  4. 事件名：计数口径以 data.type 为准（R7.1）；Completed/Terminal 兼顾 event 名
//     （保留 BASE「event 名优先」语义——`event:` 行是规范 wire 的权威来源）。
type respFrameKind uint8

const (
	respFrameOther respFrameKind = iota // 非本文件关心的事件（普通 delta 等，热路径主体）
	respFrameCreated
	respFrameItemDone
	respFrameCompleted
	respFrameFailed
	respFrameIncomplete
)

// terminal 三终态（completed/failed/incomplete）：客户端判据只认这三个。
func (k respFrameKind) terminal() bool {
	return k == respFrameCompleted || k == respFrameFailed || k == respFrameIncomplete
}

// responsesFrameInfo 一帧的分类结果。
//
//   - Kind：data.type 的类别（计数口径，R7.1：**以 data 为准**，空行门生效）；
//   - Completed：usage 嗅探口径 = data.type 或 event 名为 response.completed；
//     空行门**不作用**于它——截断末帧的 token 仍要计（Q9/#35）；
//   - Terminal：终态观测口径 = data.type 三终态之一或 event 名三终态之一，
//     空行门生效（半截帧不算已终态）。
type responsesFrameInfo struct {
	Kind      respFrameKind
	Completed bool
	Terminal  bool
}

// respTypeWirePrefix 是 Responses 流帧 type 恒为首键时的 wire 前缀
// （`{"type":"`，9 字节）。仅作常量判据，不参与解析。
const respTypeWirePrefix = `{"type":"`

var respTypeWirePrefixBytes = []byte(respTypeWirePrefix)

// classifyResponsesFrame HTTP 车道（sserelay.OnEvent）的**唯一**帧判据：
// 一次分类给出计数类别、usage 门与终态事实。
func classifyResponsesFrame(ev sserelay.Event) responsesFrameInfo {
	kind := classifyResponsesData(ev.Data)
	info := responsesFrameInfo{
		Kind:      kind,
		Completed: kind == respFrameCompleted || bytes.Equal(ev.Event, completedTypeBytes),
		Terminal:  kind.terminal() || isResponsesTerminalType(ev.Event),
	}
	// 空行门（R7.3/Q9）：relay 把 EOF 处的半截末行也当帧派发（relay.go:454-475），
	// 截断帧即便 type 已完整也不得计 calls/算终态。Completed 在门之前算好——
	// token 路径不加门（#35：截断 completed 帧 token 照计）。
	if !endsWithBlankLine(ev.Raw) {
		info.Kind = respFrameOther
		info.Terminal = false
	}
	return info
}

// classifyResponsesData WS 裸 data 版（无 event 名、无 Raw 空行语义——WS 帧本身
// 是完整消息）。零分配、可内联。
func classifyResponsesData(data []byte) respFrameKind {
	// 快路：`{"type":"` 前缀 ⇒ 直接对 type 值做字面比较（不解析、不分配）。
	if len(data) >= len(respTypeWirePrefix) && bytes.HasPrefix(data, respTypeWirePrefixBytes) {
		typ := data[len(respTypeWirePrefix):]
		if i := bytes.IndexByte(typ, '"'); i >= 0 {
			return respFrameKindOf(typ[:i])
		}
		// 无闭引号：非法截断 ⇒ 与 scanKeyValue 同结论（非字符串值/不可定位）。
		return respFrameOther
	}
	// 回退：type 非首键 / 多行 data / 顶层前有空白（scanKeyValue 单遍字节扫描）。
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	// 与 isResponsesCompleted 同款两道守卫（非字符串值 ⇒ 非本分类关心）。
	if !ok || start >= len(data) || data[start] != '"' {
		return respFrameOther
	}
	return respFrameKindOf(data[start+1 : end-1])
}

// respFrameKindOf type 值 → 类别。按长度分桶再逐字面比较：普通 delta 帧的 type
// 长度不命中任何分支，只付一次 switch（热路径主体）。
func respFrameKindOf(typ []byte) respFrameKind {
	switch len(typ) {
	case len(createdTypeBytes): // 16 = "response.created"
		if bytes.Equal(typ, createdTypeBytes) {
			return respFrameCreated
		}
	case len(failedTypeBytes): // 15 = "response.failed"
		if bytes.Equal(typ, failedTypeBytes) {
			return respFrameFailed
		}
	case len(completedTypeBytes): // 18
		if bytes.Equal(typ, completedTypeBytes) {
			return respFrameCompleted
		}
	case len(incompleteTypeBytes): // 19
		if bytes.Equal(typ, incompleteTypeBytes) {
			return respFrameIncomplete
		}
	case len(outputItemDoneTypeBytes): // 25
		if bytes.Equal(typ, outputItemDoneTypeBytes) {
			return respFrameItemDone
		}
	}
	return respFrameOther
}
