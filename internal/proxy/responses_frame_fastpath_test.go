// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 语义等价门禁（spec ws-close-truth §3 D1b/§4 A15）：被优化的分类器与**独立参考
// 实现**在语料上逐字段相等。
//
// 为什么要有独立实现：优化后的分类器用长度桶 + 判别字节 + 单次 event 名 switch，
// 这些技巧都能在读代码时"看起来对"。参考实现**直读** type 字符串（先物化成
// string 再查表），不共享任何桶/字节常量，也不调用 classifyResponsesData /
// respFrameKindOf——两条路径同时错才会漏过。
//
// 语料 = Content 判据表全量 × 6 种 event 名 × 3 种帧尾（完整 / 只缺空行 / 残尾）。

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/pkg/sserelay"
)

// 参考实现自己的字面量（**不**复用生产的字节常量）：两份声明各自独立，改一边
// 不会顺手改另一边。
var (
	refCreatedType      = []byte("response.created")
	refItemDoneType     = []byte("response.output_item.done")
	refCompletedType    = []byte("response.completed")
	refFailedType       = []byte("response.failed")
	refIncompleteType   = []byte("response.incomplete")
	refInProgressType   = []byte("response.in_progress")
	refQueuedType       = []byte("response.queued")
	refMetadataType     = []byte("response.metadata")
	refOutputItemAdded  = []byte("response.output_item.added")
	refContentPartAdded = []byte("response.content_part.added")
)

// referenceKind 是「改后语义」的独立 type 分类：scanKeyValue 定位 + 顺序逐字面
// 比较（无长度桶、无判别字节、无 wire 前缀快路）。不设空行门（门由
// referenceFrameInfo 负责）。
func referenceKind(data []byte) respFrameKind {
	start, end, ok := scanKeyValue(data, typeKeyBytes)
	if !ok || start >= len(data) || data[start] != '"' {
		return respFrameUnparsed
	}
	typ := data[start+1 : end-1]
	switch {
	case bytes.Equal(typ, refCreatedType):
		return respFrameCreated
	case bytes.Equal(typ, refItemDoneType):
		return respFrameItemDone
	case bytes.Equal(typ, refCompletedType):
		return respFrameCompleted
	case bytes.Equal(typ, refFailedType):
		return respFrameFailed
	case bytes.Equal(typ, refIncompleteType):
		return respFrameIncomplete
	case string(typ) == "codex.response.metadata", string(typ) == "responsesapi.websocket_timing":
		return respFrameProtocol
	case bytes.Equal(typ, refInProgressType),
		bytes.Equal(typ, refQueuedType),
		bytes.Equal(typ, refMetadataType),
		bytes.Equal(typ, refOutputItemAdded),
		bytes.Equal(typ, refContentPartAdded):
		return respFrameLifecycle
	}
	return respFrameOther
}

// referenceFrameInfo 是 classifyResponsesFrame 的独立参考实现（逐字段口径）：
//
//	Completed  = data.type==completed  || event=="response.completed"   （不吃空行门）
//	Incomplete = data.type==incomplete || event=="response.incomplete" （不吃空行门）
//	Terminal  = data.type 三终态之一 || event 三终态之一               （吃空行门）
//	Content   = 门前源 kind == Other || ItemDone
//	Protocol  = 门前源 kind == Protocol
//	Kind      = 源 kind，末帧无结尾空行时打回 Other
func referenceFrameInfo(ev sserelay.Event) responsesFrameInfo {
	kind := referenceKind(ev.Data)
	info := responsesFrameInfo{
		Kind:       kind,
		Completed:  kind == respFrameCompleted || bytes.Equal(ev.Event, refCompletedType),
		Incomplete: kind == respFrameIncomplete || bytes.Equal(ev.Event, refIncompleteType),
		Terminal: kind == respFrameCompleted || kind == respFrameFailed || kind == respFrameIncomplete ||
			bytes.Equal(ev.Event, refCompletedType) || bytes.Equal(ev.Event, refFailedType) ||
			bytes.Equal(ev.Event, refIncompleteType),
		Content:  kind == respFrameOther || kind == respFrameItemDone,
		Protocol: kind == respFrameProtocol,
	}
	if !endsWithBlankLine(ev.Raw) {
		info.Kind = respFrameOther
		info.Terminal = false
	}
	return info
}

// frameCorpusContent 是 A12/A12a 的全部载荷（Content 判据表逐项一一对应）。
func frameCorpusContent() []struct {
	name string
	data []byte
} {
	return []struct {
		name string
		data []byte
	}{
		{"delta", frameDeltaData},
		{"delta 非首键", frameTypeLaterDeltaData},
		{"reasoning delta", frameReasoningDeltaData},
		{"function_call_arguments delta", frameFuncArgsDeltaData},
		{"created", frameCreatedData},
		{"type 非首键 created", frameTypeLaterData},
		{"item.done", frameDoneData},
		{"completed", frameCompletedData},
		{"type 非首键 completed", frameTypeCompletedData},
		{"failed", frameFailedData},
		{"incomplete", frameIncompleteData},
		{"in_progress", frameInProgressData},
		{"queued", frameQueuedData},
		{"metadata", frameMetadataData},
		{"codex metadata", []byte(protocolMetadataFrame)},
		{"websocket timing", []byte(protocolTimingFrame)},
		{"codex metadata later", []byte(`{"headers":{},"type":"codex.response.metadata"}`)},
		{"websocket timing later", []byte(`{"sequence_number":1,"type":"responsesapi.websocket_timing"}`)},
		{"output_item.added", frameOutputItemAddedData},
		{"content_part.added", frameContentPartAddedData},
		{"content_part.done", frameContentPartDoneData},
		{"未知 type", frameUnknownTypeData},
		{"空 data", nil},
		{"空对象", []byte("{}")},
		{"非 JSON", []byte("not-json")},
		{"[DONE]", []byte("[DONE]")},
		{"type 非字符串", []byte(`{"type":123}`)},
		{"type null", []byte(`{"type":null}`)},
		{"type 非首键非字符串", []byte(`{"id":"r","type":7}`)},
		{"重复 type 键（delta 首）", frameDuplicateTypeDeltaFirst},
		{"重复 type 键（completed 首）", frameDuplicateTypeCompletedFirst},
		{"半截帧（type 值之后）", frameHalfAfterTypeData},
		{"半截帧（type 值之内）", frameHalfInTypeData},
	}
}

// frameCorpusEvents 是 event 名语料：空（data-only）、三终态、主流 delta、created。
var frameCorpusEvents = []string{
	"",
	"response.completed",
	"response.failed",
	"response.incomplete",
	"response.output_text.delta",
	"response.created",
}

// frameCorpusTail 是三种真实帧尾（relay 的三种产物）。
var frameCorpusTail = []struct {
	name string
	raw  func(event string, data []byte) []byte
}{
	{"完整", func(event string, data []byte) []byte {
		var b strings.Builder
		if event != "" {
			b.WriteString("event: " + event + "\ndata: ")
		} else {
			b.WriteString("data: ")
		}
		b.Write(data)
		b.WriteString("\n\n")
		return []byte(b.String())
	}},
	{"只缺结尾空行", func(event string, data []byte) []byte {
		var b strings.Builder
		if event != "" {
			b.WriteString("event: " + event + "\ndata: ")
		} else {
			b.WriteString("data: ")
		}
		b.Write(data)
		b.WriteString("\n")
		return []byte(b.String())
	}},
	{"残尾（无行终止符）", func(event string, data []byte) []byte {
		var b strings.Builder
		if event != "" {
			b.WriteString("event: " + event + "\ndata: ")
		} else {
			b.WriteString("data: ")
		}
		b.Write(data)
		return []byte(b.String())
	}},
}

// TestClassifyResponsesFrameMatchesReference A15：优化实现与独立参考实现在
// 语料全量上**逐字段**（Kind/Completed/Incomplete/Terminal/Content/Protocol）相等。
func TestClassifyResponsesFrameMatchesReference(t *testing.T) {
	content := frameCorpusContent()
	require.NotEmpty(t, content)
	checked := 0
	for _, payload := range content {
		for _, event := range frameCorpusEvents {
			for _, tail := range frameCorpusTail {
				name := payload.name + "/" + event + "/" + tail.name
				t.Run(name, func(t *testing.T) {
					ev := sserelay.Event{Event: []byte(event), Data: payload.data, Raw: tail.raw(event, payload.data)}
					got := classifyResponsesFrame(ev)
					want := referenceFrameInfo(ev)
					require.Equal(t, want.Kind, got.Kind, "Kind")
					require.Equal(t, want.Completed, got.Completed, "Completed")
					require.Equal(t, want.Incomplete, got.Incomplete, "Incomplete")
					require.Equal(t, want.Terminal, got.Terminal, "Terminal")
					require.Equal(t, want.Content, got.Content, "Content")
					require.Equal(t, want.Protocol, got.Protocol, "Protocol")
				})
				checked++
			}
		}
	}
	// 语料矩阵规模下限（spec §D1b：A12 全表 × 6 event 名 × 3 帧尾）——防止有人
	// 删语料把门禁悄悄变小。
	require.Equal(t, len(content)*len(frameCorpusEvents)*len(frameCorpusTail), checked)
	require.GreaterOrEqual(t, checked, 29*6*3)
}
