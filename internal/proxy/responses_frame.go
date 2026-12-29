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
// （caller_responses / codex_responses_http / caller_converted / ws_rounds）
// 共用本文件；禁止在各车道复制 type 判据。
//
// 判据分层：
//  1. wire 快路：data 以 `{"type":"` 开头时直接定位 type，前缀未命中时回退；
//  2. 回退：HTTP classifyResponsesFrame 经 scanResponsesFrameType 单遍定位裸 type
//     和错误声明；WS classifyResponsesWSData 经 responsesDataType 取裸 type
//     （scanKeyValue 回退），按需处理转义键和值；
//  3. HTTP 空行门：截断末帧（ev.Raw 无结尾空行）不计 calls、不算终态（R7.3/Q9）——
//     但 Completed / Incomplete 在门前计算，token 照计（#35）。
//  4. HTTP 事件名：计数以 data.type 为准（R7.1）；Completed/Incomplete/Terminal
//     各标志在空行门前独立取 data.type 与 event 名的并集。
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
	respFrameProtocol // Transport metadata/timing, distinct from lifecycle events that still start TTFT.

	// 仅原生 WS 的生命周期/控制事件；不能改变 HTTP 的 Content/Terminal 语义。
	respFrameError
	respFrameRejected
	respFrameCancelled
	respFrameInterrupt
	respFrameDelta
	respFrameOutputDone
)

// The HTTP prelude needs the exact literal, not just Lifecycle or Protocol.
// Keep only its discriminator; the relay owns the frame bytes.
type responsePreludeKind uint8

const (
	preludeUnknown responsePreludeKind = iota
	preludeCodexMetadata
	preludeWebsocketTiming
	preludeCreated
	preludeProgress
	preludeQueued
	preludeMetadata
	preludeItemAdded
	preludePartAdded
)

// 结构帧（Lifecycle）与协议帧（Protocol）的字面量。
var (
	// 15 字节桶与 response.failed 共桶（见 responsesTypeKinds 的长度桶注释）。
	queuedTypeBytes = []byte("response.queued")
	// 17 / 20 字节桶：单字面量。
	metadataTypeBytes   = []byte("response.metadata")
	inProgressTypeBytes = []byte("response.in_progress")
	// 26 字节桶与主流 delta（response.output_text.delta）共桶 ⇒ 必须先比判别
	// 字节 typ[16]（'i' = output_item.added，'t' = output_text.delta）。
	outputItemAddedTypeBytes = []byte("response.output_item.added")
	// 27 字节桶：单字面量。
	contentPartAddedTypeBytes = []byte("response.content_part.added")
	codexMetadataTypeBytes    = []byte("codex.response.metadata")
	websocketTimingTypeBytes  = []byte("responsesapi.websocket_timing")
)

// terminal 三终态（completed/failed/incomplete）：客户端判据只认这三个。
func (k respFrameKind) terminal() bool {
	return k == respFrameCompleted || k == respFrameFailed || k == respFrameIncomplete
}

// usageTerminal usage 口径的终态：completed **或** incomplete，**不含 failed**
// （spec backlog-behavior-fixes S2）。
//
// `response.failed` 即使带 `response.usage` 也不采样；`response.incomplete` 的
// usage 可能是该轮唯一的用量（如 `max_output_tokens` 截断）。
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
	Kind         respFrameKind
	Completed    bool
	Incomplete   bool
	Terminal     bool
	Content      bool
	ErrorEvent   bool // Explicit or inferred error, independent of content and terminal semantics.
	Rejected     bool // Declaration only: does not change delivery or terminal semantics.
	FailureEvent bool // SDK candidate, including escaped and unterminated declarations. Not a replay or risk signal.
	Protocol     bool // Source kind before the blank-line gate; excludes only these events from TTFT.

	prelude responsePreludeKind // Complete candidate only, not permission to disclose it.
}

// usageTerminal usage 口径的终态（info 版）：`Completed || Incomplete`。
//
// Completed / Incomplete 在分类器里**已合并两个来源**（data.type 与 event 名）
// 且都算在空行门之前 ⇒ 本谓词就是「这一帧该不该按正常用量记账」的唯一答案。
// 已有 info 的站点一律用它，**不要**再各自写一遍 `Completed || Incomplete`
// （同一事实写两处就会再次漂移——incomplete 就是这样漏掉的），也不要为了拿它
// 重新分类一次裸字节。
func (i responsesFrameInfo) usageTerminal() bool { return i.Completed || i.Incomplete }

// respTypeWirePrefix 是 Responses 流帧 type 恒为首键时的 wire 前缀
// （`{"type":"`，9 字节）。仅作常量判据，不参与解析。
const respTypeWirePrefix = `{"type":"`

// classifyResponsesFrame HTTP 车道（OnEvent 或 ProcessFrame）的**唯一**帧判据：
// 一次分类给出计数类别、usage 门、终态事实与「是否已交付内容」。
func classifyResponsesFrame(ev sserelay.Event) responsesFrameInfo {
	info, _ := classifyResponsesSource(ev, false)
	return info
}

// Only an unresolved review needs the cancellation veto. Reuse the source
// selector without changing the delivery, failure or usage classification.
func classifyResponsesSource(ev sserelay.Event, checkCancellation bool) (responsesFrameInfo, bool) {
	event := eventTerminalKind(ev.Event)
	eventError := len(ev.Event) == len("error") && bytes.EqualFold(ev.Event, []byte("error"))
	var raw, escaped []byte
	var declared bool
	if wire := responsesWireValue(ev.Data); wire != nil {
		raw = responsesWireType(wire)
	} else {
		raw, declared, escaped = scanResponsesFrameType(ev)
	}
	typ := responsesTypeText(raw)
	// As for WS, no lifecycle or error declaration ends in .delta. A
	// truncated delta is still content; independent event names win above.
	const delta = ".delta"
	if event == respFrameOther && !eventError && len(typ) >= len(delta) && string(typ[len(typ)-len(delta):]) == delta {
		return responsesFrameInfo{Kind: respFrameOther, Content: true}, false
	}
	if len(typ) >= len("error") && len(typ) <= 6*len("error") && (typ[0] == 'e' || typ[0] == '\\') {
		declared = string(typ) == "error" || modelStringEquals(raw, "error")
	}
	kind, prelude := responsesTypeKinds(typ)
	rejected := string(typ) == "response.rejected" || string(ev.Event) == "response.rejected"
	failure := eventError || declared || event == respFrameFailed || kind == respFrameFailed || rejected
	var cancelled bool
	// No known literal kind can be a cancellation or an escaped refusal.
	// Only an unknown selector or escaped key needs the quoted source value.
	if escaped != nil || kind == respFrameOther && len(typ) > len(failedTypeBytes) {
		if escaped != nil {
			raw = escaped
		}
		cancelled = checkCancellation && len(raw) >= len(`"response.cancelled"`) && modelStringEquals(raw, "response.cancelled")
		failure = failure || modelStringEquals(raw, "response.failed") || modelStringEquals(raw, "response.rejected")
	}
	// The blank-line gate affects only delivery and counting. Keep the source
	// kind for usage and content, and construct the return value just once.
	delivered, terminal := kind, kind.terminal() || event != respFrameOther
	if (kind != respFrameOther || terminal) && !endsWithBlankLine(ev.Raw) {
		delivered, terminal, prelude = respFrameOther, false, preludeUnknown
	}
	return responsesFrameInfo{
		Kind:         delivered,
		prelude:      prelude,
		ErrorEvent:   eventError || declared && (string(typ) == "error" || endsWithBlankLine(ev.Raw)),
		Rejected:     rejected,
		FailureEvent: failure,
		Completed:    kind == respFrameCompleted || event == respFrameCompleted,
		Incomplete:   kind == respFrameIncomplete || event == respFrameIncomplete,
		Terminal:     terminal,
		Content:      kind == respFrameOther || kind == respFrameItemDone,
		Protocol:     kind == respFrameProtocol,
	}, cancelled
}

// A quoted empty string and a missing or non-string type have different kinds.
func responsesTypeText(raw []byte) []byte {
	if len(raw) < 2 || raw[0] != '"' {
		return nil
	}
	return raw[1 : len(raw)-1]
}

// Keep the first literal type for delivery and billing. Only when it is absent
// may an escaped key supply a refusal or cancellation hint, never a frame kind.
func scanResponsesFrameType(ev sserelay.Event) (raw []byte, declared bool, escaped []byte) {
	data := ev.Data
	i := skipSpace(data, 0)
	if i == len(data) || data[i] != '{' {
		return nil, false, nil
	}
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
		// A truncated bare object must also reach the SDK's unsafe verdict.
		if len(ev.Event) == 0 && start < len(data) && data[start] == '{' && modelStringEquals(key, "error") {
			declared = true
		}
		end := skipValue(data, start)
		if end <= start {
			break
		}
		if string(key) == `"type"` {
			return data[start:end], false, nil
		}
		if len(key) > len(`"type"`) && escaped == nil && modelStringEquals(key, "type") {
			escaped = data[start:end]
		}
		i = skipSpace(data, end)
		if i == len(data) || data[i] != ',' {
			break
		}
	}
	if escaped != nil {
		return nil, modelStringEquals(escaped, "error"), escaped
	}
	return nil, declared, nil
}

// One event name can declare at most one terminal. Its contribution to
// usage and delivery stays independent of the data selector.
func eventTerminalKind(event []byte) respFrameKind {
	switch len(event) {
	case len(completedTypeBytes):
		if bytes.Equal(event, completedTypeBytes) {
			return respFrameCompleted
		}
	case len(failedTypeBytes):
		if bytes.Equal(event, failedTypeBytes) {
			return respFrameFailed
		}
	case len(incompleteTypeBytes):
		if bytes.Equal(event, incompleteTypeBytes) {
			return respFrameIncomplete
		}
	}
	return respFrameOther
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

func respFrameKindOf(typ []byte) respFrameKind {
	kind, _ := responsesTypeKinds(typ)
	return kind
}

// responsesTypeKinds 按 type 长度分桶再逐字面比较。
//
// **长度桶陷阱**：`len(某个 []byte var)` 不是常量 ⇒ 两个 case 长度相同时后者是
// **静默死分支**（首匹配者胜，编译不报错）。所以 response.queued(15) 必须并入
// response.failed 的 case 用第二个 bytes.Equal 判，而 26 字节桶里
// response.output_item.added 与主流 delta response.output_text.delta 共桶 ⇒
// 先用判别字节 typ[16] 筛掉 delta（'t'），再付一次 memequal。
func responsesTypeKinds(typ []byte) (respFrameKind, responsePreludeKind) {
	switch len(typ) {
	case len(createdTypeBytes): // 16 = "response.created"
		if bytes.Equal(typ, createdTypeBytes) {
			return respFrameCreated, preludeCreated
		}
	case len(failedTypeBytes): // 15 = "response.failed" / "response.queued"
		if bytes.Equal(typ, failedTypeBytes) {
			return respFrameFailed, preludeUnknown
		}
		if bytes.Equal(typ, queuedTypeBytes) {
			return respFrameLifecycle, preludeQueued
		}
	case len(metadataTypeBytes): // 17 = "response.metadata"
		if bytes.Equal(typ, metadataTypeBytes) {
			return respFrameLifecycle, preludeMetadata
		}
	case len(completedTypeBytes): // 18
		if bytes.Equal(typ, completedTypeBytes) {
			return respFrameCompleted, preludeUnknown
		}
	case len(incompleteTypeBytes): // 19
		if bytes.Equal(typ, incompleteTypeBytes) {
			return respFrameIncomplete, preludeUnknown
		}
	case len(inProgressTypeBytes): // 20 = "response.in_progress"
		if bytes.Equal(typ, inProgressTypeBytes) {
			return respFrameLifecycle, preludeProgress
		}
	case len(outputItemDoneTypeBytes): // 25
		if bytes.Equal(typ, outputItemDoneTypeBytes) {
			return respFrameItemDone, preludeUnknown
		}
	case len(outputItemAddedTypeBytes): // 26 = output_item.added / output_text.delta
		// 判别字节：'i' 才是 output_item.added；主流 delta 在此停手（一次字节比较）。
		if typ[16] == 'i' && bytes.Equal(typ, outputItemAddedTypeBytes) {
			return respFrameLifecycle, preludeItemAdded
		}
	case len(contentPartAddedTypeBytes): // 27 = "response.content_part.added"
		if bytes.Equal(typ, contentPartAddedTypeBytes) {
			return respFrameLifecycle, preludePartAdded
		}
	case len(codexMetadataTypeBytes): // 23
		if bytes.Equal(typ, codexMetadataTypeBytes) {
			return respFrameProtocol, preludeCodexMetadata
		}
	case len(websocketTimingTypeBytes): // 29
		if bytes.Equal(typ, websocketTimingTypeBytes) {
			return respFrameProtocol, preludeWebsocketTiming
		}
	case 0:
		if typ == nil {
			return respFrameUnparsed, preludeUnknown
		}
	}
	return respFrameOther, preludeUnknown
}
