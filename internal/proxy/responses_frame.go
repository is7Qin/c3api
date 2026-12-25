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
//  2. 回退：HTTP 单遍定位裸 type 和解码后的错误声明；WS 沿用 scanKeyValue；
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
	// respFrameLifecycle 只报告进度、不携带任何内容的结构帧（in_progress /
	// queued / metadata / output_item.added / content_part.added）。它**只**服务
	// 于 Content 判据与长度桶的正确性：既有消费者（counts.onFrame / 终态 /
	// terminal()）对新取值一律惰性（落 default）。
	respFrameLifecycle
	// respFrameUnparsed 不可解析成分类的载荷：无 type / 非字符串 type / 无闭引号 /
	// 非 JSON（含 [DONE]）。同样只服务于 Content 判据——**不**等于「未知事件名」：
	// 未知的字符串 type 落 respFrameOther（见 Content 的 fail-safe 方向）。
	respFrameUnparsed

	// 仅原生 WS 的生命周期/控制事件；不能改变 HTTP 的 Content/Terminal 语义。
	respFrameError
	respFrameRejected
	respFrameCancelled
	respFrameInterrupt
	respFrameDelta
	respFrameOutputDone
)

// 结构帧（Lifecycle）与不可解析载荷的字面量。**只**在本文件使用；`strip_scan.go`
// 的字节常量组不为它们扩表（那里是 usage 键与既有事件名）。
var (
	// 15 字节桶与 response.failed 共桶（见 respFrameKindOf 的长度桶注释）。
	queuedTypeBytes = []byte("response.queued")
	// 17 / 20 字节桶：单字面量。
	metadataTypeBytes   = []byte("response.metadata")
	inProgressTypeBytes = []byte("response.in_progress")
	// 26 字节桶与主流 delta（response.output_text.delta）共桶 ⇒ 必须先比判别
	// 字节 typ[16]（'i' = output_item.added，'t' = output_text.delta）。
	outputItemAddedTypeBytes = []byte("response.output_item.added")
	// 27 字节桶：单字面量。
	contentPartAddedTypeBytes = []byte("response.content_part.added")
)

// terminal 三终态（completed/failed/incomplete）：客户端判据只认这三个。
func (k respFrameKind) terminal() bool {
	return k == respFrameCompleted || k == respFrameFailed || k == respFrameIncomplete
}

// usageTerminal usage 口径的终态：completed **或** incomplete，**不含 failed**
// （spec backlog-behavior-fixes S2）。
//
// 为什么不是 terminal() 的三个都算：`response.failed` 的帧体（respEnvelope）也带
// `response.usage`，但那一轮没有可交付产出、不该按正常用量计费——失败轮记账走
// 错误行（err_logs / RoundAborted），不是 usage_logs。为什么必须加 incomplete：
// 它带的 usage 是那一轮**唯一**的用量（`max_output_tokens` 截断是合法的一轮），
// 漏认就等于计 0（spec gemini-to-resp §6.3）。
func (k respFrameKind) usageTerminal() bool {
	return k == respFrameCompleted || k == respFrameIncomplete
}

// responsesFrameInfo 一帧的分类结果。
//
//   - Kind：data.type 的类别（计数口径，R7.1：**以 data 为准**，空行门生效）；
//   - Completed：usage 嗅探口径 = data.type 或 event 名为 response.completed；
//     空行门**不作用**于它——截断末帧的 token 仍要计（Q9/#35）；
//   - Incomplete：同口径的 usage 嗅探门 = data.type 或 event 名为
//     response.incomplete（spec gemini-to-resp §6.3：流式截断也是终态，它带的
//     usage 是这一轮**唯一**的用量，漏掉就等于计 0）；
//   - Terminal：终态观测口径 = data.type 三终态之一或 event 名三终态之一，
//     空行门生效（半截帧不算已终态）；
//   - Content：**是否已交付过真实内容**（spec ws-close-truth §3 D1）——由**源**
//     分类（空行门之前）派生，因此截断的内容帧仍算内容、截断的结构帧仍不算。
//     它不属于 Kind 的谓词，也不参与门体内任何写回。
type responsesFrameInfo struct {
	Kind       respFrameKind
	Completed  bool
	Incomplete bool
	Terminal   bool
	Content    bool
	ErrorEvent bool // Explicit or inferred error, independent of content and terminal semantics.
}

// usageTerminal usage 口径的终态（info 版）：`Completed || Incomplete`。
//
// Completed / Incomplete 在分类器里**已合并两个来源**（data.type 与 event 名）
// 且都算在空行门之前 ⇒ 本谓词就是「这一帧该不该按正常用量记账」的唯一答案。
// 已有 info 的站点一律用它，**不要**再各自写一遍 `Completed || Incomplete`
// （同一事实写两处就会再次漂移——incomplete 就是这样漏掉的），也不要为了拿它
// 重新分类一次裸字节（`responsesTerminalUsage` 只服务只有字节的站点）。
func (i responsesFrameInfo) usageTerminal() bool { return i.Completed || i.Incomplete }

// respTypeWirePrefix 是 Responses 流帧 type 恒为首键时的 wire 前缀
// （`{"type":"`，9 字节）。仅作常量判据，不参与解析。
const respTypeWirePrefix = `{"type":"`

// classifyResponsesFrame HTTP 车道（sserelay.OnEvent）的**唯一**帧判据：
// 一次分类给出计数类别、usage 门、终态事实与「是否已交付内容」。
func classifyResponsesFrame(ev sserelay.Event) responsesFrameInfo {
	// event 名（`event:` 行）带来的两个事实一次算完（spec ws-close-truth §3 D1b-1）：
	// BASE 为 Completed 付一次 bytes.Equal、为 Terminal 再付三次，而热路径主体
	// （delta）的 event 名是 26 字节 ⇒ 一次长度 switch 就落 default，全假。
	eventCompleted, eventIncomplete, eventTerminal := eventNameFacts(ev.Event)
	eventError := len(ev.Event) == len("error") && bytes.EqualFold(ev.Event, []byte("error"))
	var raw []byte
	var declared bool
	if wire := responsesWireValue(ev.Data); wire != nil {
		raw = responsesWireType(wire)
	} else {
		raw, declared = scanResponsesFrameType(ev)
	}
	typ := responsesTypeText(raw)
	// As for WS, no lifecycle or error declaration ends in .delta. A
	// truncated delta is still content; independent event names win above.
	const delta = ".delta"
	if !eventTerminal && !eventError && len(typ) >= len(delta) && string(typ[len(typ)-len(delta):]) == delta {
		return responsesFrameInfo{Kind: respFrameOther, Content: true}
	}
	if len(typ) >= len("error") && len(typ) <= 6*len("error") && (typ[0] == 'e' || typ[0] == '\\') {
		declared = string(typ) == "error" || endsWithBlankLine(ev.Raw) && modelStringEquals(raw, "error")
	}
	kind := respFrameKindOf(typ)
	info := responsesFrameInfo{
		Kind:       kind,
		ErrorEvent: declared || eventError,
		// Completed / Incomplete **必须门前算**（#35：截断终态帧的 token 照计）。
		Completed:  kind == respFrameCompleted || eventCompleted,
		Incomplete: kind == respFrameIncomplete || eventIncomplete,
		Terminal:   kind.terminal() || eventTerminal,
		// Content 由**源** kind 派生（门前，spec §3 D1）：截断的内容帧仍是内容、
		// 截断的结构帧仍不是内容。未知字符串 type 落 respFrameOther ⇒ 算内容
		// （fail-safe 方向：宁可少一次冷却，不可错罚健康账号；见 I7）。
		Content: kind == respFrameOther || kind == respFrameItemDone,
	}
	// 空行门（R7.3/Q9）：relay 把 EOF 处的半截末行也当帧派发（relay.go:454-475），
	// 截断帧即便 type 已完整也不得计 calls/算终态。Completed 在门之前算好——
	// token 路径不加门（#35：截断 completed 帧 token 照计）。
	//
	// 按需执行（spec ws-close-truth §3 D1b-2）：门前已是 Other 且非终态时，门体
	// 只会写回同样的值（Kind=Other 已是、Terminal=false 已是）⇒ 跳过等价，省掉
	// 每帧一次结尾字节检查。门体本身与 BASE 逐字节相同。
	if kind != respFrameOther || info.Terminal {
		if !endsWithBlankLine(ev.Raw) {
			info.Kind = respFrameOther
			info.Terminal = false
		}
	}
	return info
}

// A quoted empty string and a missing or non-string type have different kinds.
func responsesTypeText(raw []byte) []byte {
	if len(raw) < 2 || raw[0] != '"' {
		return nil
	}
	return raw[1 : len(raw)-1]
}

// Keep the first literal type for delivery and billing. Only when it is absent
// may an escaped key or bare error object supply the veto, never a frame kind.
func scanResponsesFrameType(ev sserelay.Event) ([]byte, bool) {
	data := ev.Data
	i := skipSpace(data, 0)
	if i == len(data) || data[i] != '{' {
		return nil, false
	}
	var escaped, envelope []byte
	for i = skipSpace(data, i+1); i < len(data) && data[i] == '"'; i = skipSpace(data, i+1) {
		next := skipJSONString(data, i)
		if next < 0 {
			break
		}
		key := data[i:next]
		i = skipSpace(data, next)
		if i == len(data) || data[i] != ':' {
			break
		}
		start := skipSpace(data, i+1)
		end := skipValue(data, start)
		if end <= start {
			break
		}
		value := data[start:end]
		switch {
		case string(key) == `"type"`:
			return value, false
		case len(key) > len(`"type"`) && escaped == nil && modelStringEquals(key, "type"):
			escaped = value
		case len(key) >= len(`"error"`) && len(ev.Event) == 0 && envelope == nil && modelStringEquals(key, "error"):
			envelope = value
		}
		i = skipSpace(data, end)
		if i == len(data) || data[i] != ',' {
			break
		}
	}
	return nil, endsWithBlankLine(ev.Raw) && (modelStringEquals(escaped, "error") ||
		escaped == nil && len(envelope) > 0 && envelope[0] == '{')
}

// eventNameFacts `event:` 行 ⇒ (Completed, Incomplete, Terminal) 三个事实。单次
// 长度分支：长度不命中即三个事实都假（主流 delta 事件名 26 字节，一次 switch
// 落 default）。语义与 BASE 的 `event == completed` + isResponsesTerminalType(event)
// 一致；Incomplete 只多认出 `response.incomplete`（终态 + 用量门）。
func eventNameFacts(event []byte) (completed, incomplete, terminal bool) {
	switch len(event) {
	case len(completedTypeBytes): // 18 = "response.completed"
		if bytes.Equal(event, completedTypeBytes) {
			return true, false, true
		}
	case len(failedTypeBytes): // 15 = "response.failed"
		if bytes.Equal(event, failedTypeBytes) {
			return false, false, true
		}
	case len(incompleteTypeBytes): // 19 = "response.incomplete"
		if bytes.Equal(event, incompleteTypeBytes) {
			return false, true, true
		}
	}
	return false, false, false
}

// classifyResponsesData 裸 data 版（无 event 名、无 Raw 空行语义）。零分配。
//
// 无有效 type 返回 respFrameUnparsed，而不是 respFrameOther：两者在
// 计数/终诊口径上等价（都不计 calls、不算终态），但 Content 判据必须区分——「未知
// 的字符串 type」算内容，「压根没解析出 type」不算（spec ws-close-truth §3 D1）。
func classifyResponsesData(data []byte) respFrameKind {
	return respFrameKindOf(responsesDataType(data))
}

// HTTP 与 WS 共用 wire 快路。保留开引号，转义值可直接用原区间比较；
// 命中前缀但没有闭引号时不重新扫描。
func responsesWireValue(data []byte) []byte {
	if len(data) >= len(respTypeWirePrefix) && string(data[:len(respTypeWirePrefix)]) == respTypeWirePrefix {
		return data[len(respTypeWirePrefix)-1:]
	}
	return nil
}

func responsesWireType(wire []byte) []byte {
	if i := bytes.IndexByte(wire[1:], '"'); i >= 0 {
		return wire[:i+2]
	}
	return nil
}

func responsesDataType(data []byte) []byte {
	if wire := responsesWireValue(data); wire != nil {
		return responsesTypeText(responsesWireType(wire))
	}
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok {
		return nil
	}
	return responsesTypeText(data[start:end])
}

// Only a missing literal selector needs the escaped-key fallback. Request
// patches keep their independent, literal-only selector contract.
func wsEscapedType(data []byte) []byte {
	if !bytes.Contains(data, backslashUBytes) {
		return nil
	}
	var field [1][]byte
	scanUniqueTopLevelKeys(data, []string{"type"}, field[:])
	return field[0]
}

func wsClientType(data []byte) []byte {
	if start, end, ok := scanKeyValue(data, typeKeyBytes); ok {
		return data[start:end]
	}
	return wsEscapedType(data)
}

// 仅 WS 识别 SDK 原生协议的转义选择器、拒绝、取消与中断回执。
func classifyResponsesWSData(data []byte) respFrameKind {
	typ := responsesDataType(data)
	if typ == nil {
		field := wsEscapedType(data)
		if len(field) < 2 || field[0] != '"' {
			return respFrameUnparsed
		}
		typ = field[1 : len(field)-1]
	}
	// No lifecycle type ends in .delta. Skip the length table entirely on
	// ordinary WS content, including the common 26-byte type.
	if bytes.HasSuffix(typ, []byte(".delta")) {
		return respFrameDelta
	}
	kind := respFrameKindOf(typ)
	if kind != respFrameOther {
		return kind
	}
	if bytes.IndexByte(typ, '\\') >= 0 {
		typ = decodeUnicodeEscapes(typ)
		if bytes.HasSuffix(typ, []byte(".delta")) {
			return respFrameDelta
		}
		kind = respFrameKindOf(typ)
	}
	switch string(typ) {
	case "error":
		return respFrameError
	case "response.rejected":
		return respFrameRejected
	case "response.cancelled":
		return respFrameCancelled
	case "response.interrupt", "response.interrupt.accepted", "response.interrupt.failed":
		return respFrameInterrupt
	}
	// output_text.done、content_part.done 等携带内容；response.done 本身是尾帧。
	if kind == respFrameOther && len(typ) > len("response.done") && bytes.HasSuffix(typ, []byte(".done")) && bytes.HasPrefix(typ, []byte("response.")) {
		return respFrameOutputDone
	}
	return kind
}

// respFrameKindOf type 值 → 类别。按长度分桶再逐字面比较：普通 delta 帧的 type
// 长度不命中任何分支，只付一次 switch（热路径主体）。
//
// **长度桶陷阱**：`len(某个 []byte var)` 不是常量 ⇒ 两个 case 长度相同时后者是
// **静默死分支**（首匹配者胜，编译不报错）。所以 response.queued(15) 必须并入
// response.failed 的 case 用第二个 bytes.Equal 判，而 26 字节桶里
// response.output_item.added 与主流 delta response.output_text.delta 共桶 ⇒
// 先用判别字节 typ[16] 筛掉 delta（'t'），再付一次 memequal。
func respFrameKindOf(typ []byte) respFrameKind {
	switch len(typ) {
	case len(createdTypeBytes): // 16 = "response.created"
		if bytes.Equal(typ, createdTypeBytes) {
			return respFrameCreated
		}
	case len(failedTypeBytes): // 15 = "response.failed" / "response.queued"
		if bytes.Equal(typ, failedTypeBytes) {
			return respFrameFailed
		}
		if bytes.Equal(typ, queuedTypeBytes) {
			return respFrameLifecycle
		}
	case len(metadataTypeBytes): // 17 = "response.metadata"
		if bytes.Equal(typ, metadataTypeBytes) {
			return respFrameLifecycle
		}
	case len(completedTypeBytes): // 18
		if bytes.Equal(typ, completedTypeBytes) {
			return respFrameCompleted
		}
	case len(incompleteTypeBytes): // 19
		if bytes.Equal(typ, incompleteTypeBytes) {
			return respFrameIncomplete
		}
	case len(inProgressTypeBytes): // 20 = "response.in_progress"
		if bytes.Equal(typ, inProgressTypeBytes) {
			return respFrameLifecycle
		}
	case len(outputItemDoneTypeBytes): // 25
		if bytes.Equal(typ, outputItemDoneTypeBytes) {
			return respFrameItemDone
		}
	case len(outputItemAddedTypeBytes): // 26 = output_item.added / output_text.delta
		// 判别字节：'i' 才是 output_item.added；主流 delta 在此停手（一次字节比较）。
		if typ[16] == 'i' && bytes.Equal(typ, outputItemAddedTypeBytes) {
			return respFrameLifecycle
		}
	case len(contentPartAddedTypeBytes): // 27 = "response.content_part.added"
		if bytes.Equal(typ, contentPartAddedTypeBytes) {
			return respFrameLifecycle
		}
	case 0:
		if typ == nil {
			return respFrameUnparsed
		}
	}
	return respFrameOther
}
