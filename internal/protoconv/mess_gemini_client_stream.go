// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"github.com/tidwall/gjson"
)

// gemini 上游 → Anthropic Messages 客户端的流式面（spec resp-mess-to-gemini
// §4.6.2，T3-2）。
//
// 帧序列（**无 `ping`**）：
//
//	message_start → content_block_start / content_block_delta / content_block_stop
//	              （逐块）→ message_delta{usage} → message_stop
//
// 三处硬约束：
//  1. `message_start.message.usage` 写 0：gemini 的 `promptTokenCount` 常只在末帧
//     出现，首帧就写终值等于在流开始时告诉客户端「零消耗」；终值以
//     `message_delta.usage` 为准（`messUsageOf(m.chatUsage(), m.dir)`）。
//  2. `message_stop` 必须在**干净 EOF** 也发 ⇒ 本文件的终态出口
//     `geminiMessClientTerminal` 首行 `if m.done` 守卫 + 置位，`Finish()` 的 EOF
//     收尾共用它（缺了它客户端只看到半截流）。
//  3. 块级的 `blockStarted/blockStopped` 必须维护：`closeOpenBlocks()` 靠它们补
//     `content_block_stop`（不维护 ⇒ 未闭合块永不收尾，客户端把后续消息当成同一块）。

// mapGeminiSourceFrameMess 一个 gemini 帧 → Messages 事件序列（drop=true 丢弃该帧）。
func (m *StreamMapper) mapGeminiSourceFrameMess(data []byte) ([]byte, bool) {
	if m.done {
		// 终态已交付：其后帧一律丢弃，但**必须计数**（同包先例
		// `frame_after_terminal`）。
		noteRespDrop(m.dir, geminiRespDropFrameAfterTerminal)
		return nil, true
	}
	raw := trimSpaceBytes(data)
	if len(raw) == 0 {
		return nil, true
	}
	if bytesEq(raw, "[DONE]") {
		noteRespDrop(m.dir, geminiRespDropDoneMarker)
		return nil, true
	}
	if !gjson.ValidBytes(raw) {
		noteRespDrop(m.dir, geminiRespDropFrameInvalidJSON)
		return nil, true
	}
	if out, ok := m.gemMessError(raw); ok {
		// 上游错误帧：不发明正常终态（不补 message_stop 的假成功），直接把错误
		// 交给客户端并置 m.done（`resp_mess.go` 的既有口径）。
		return out, false
	}
	src := parseGeminiSource(raw, m.dir)
	if m.id == "" {
		m.id = "msg_" + geminiRespItemBase(src)
	}
	if m.model == "" {
		m.model = src.modelVersion
	}
	// usageMetadata 是累计值：逐字段存在才覆盖（唯一实现 `geminiChatUsageApply`；
	// `m.gemThoughts` 供 resp 面单列 reasoning_tokens，mess 面的输出已含 thoughts）。
	m.geminiChatUsageApply(src)
	m.ensureBlocks()
	// 块状态：`chatAlloc` 的单调 index 表 + 「当前开着哪一块」的两字段
	// （`messBlockOpen`/`messBlockKind` 的零值即「没有块开着」，与 text/thinking/
	// tool_use 三 kind 都不相等）。
	m.ensureIndexes()
	if !src.hasCandidates {
		if src.blockReason != "" {
			// 上游拦下这轮（0 候选）：mess 面是 refusal（不是空回答）。
			noteRespDrop(m.dir, geminiRespDropPromptFeedback)
			m.blocked = true
			return append(m.gemMessStart(), m.geminiMessClientTerminal()...), false
		}
		return nil, true
	}
	out := m.gemMessStart()
	out = append(out, m.gemMessCandidateFrames(src)...)
	if geminiCand0Finish(src) != "" {
		// `finishReason` 到达 ⇒ gemini 的天然结束标记：立刻交付终态
		// （未闭合块补 stop + message_delta + message_stop）。
		return append(out, m.geminiMessClientTerminal()...), false
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, false
}

// gemMessStart `message_start`（懒发一次）：首帧（或终态兜底）前补上，因为
// Anthropic 客户端要求每条 message 先有 message_start。
func (m *StreamMapper) gemMessStart() []byte {
	if m.started {
		return nil
	}
	m.started = true
	return EncodeFrame("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": m.id, "type": "message", "role": "assistant", "model": m.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			// 占位 0：终值在 message_delta.usage（见文件头约束 1）。
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

// gemMessCandidateFrames candidates[0] 的增量事件（多候选只取第一个，内容丢弃并
// 计数一次 `candidates_nonzero`）。
func (m *StreamMapper) gemMessCandidateFrames(src geminiSource) []byte {
	if len(src.candidates) == 0 {
		return nil
	}
	if len(src.candidates) > 1 {
		noteRespDrop(m.dir, geminiRespDropCandidatesNonzero)
	}
	var out []byte
	for _, p := range src.candidates[0].parts {
		switch {
		case p.fnName != "":
			out = append(out, m.gemMessToolUse(p)...)
		case p.text != "" && p.thought:
			out = append(out, m.gemMessThinking(p.text)...)
		case p.text != "":
			out = append(out, m.gemMessText(p.text)...)
		case p.unsupported != "":
			noteRespDrop(m.dir, p.unsupported)
		}
	}
	if fin := src.candidates[0].finish; fin != "" {
		m.reason = fin // gemini 词汇，终态由 geminiStopToMess 翻译
	}
	return out
}

// gemMessOpenBlock 打开一个内容块并返回它的 index（块内状态由调用方随后填）。
//
// Anthropic 的流式块是**顺序**的（`content_block_start` → delta* →
// `content_block_stop`），不能交叉：下一块开始前，上一块必须先 stop，否则客户端
// 会把两块拼成一个（或直接判定流损坏）。gemini 的 parts 是自由序列
// （`thought` / 文本 / `functionCall` 可以同帧交错），所以切换点必须自己补。
func (m *StreamMapper) gemMessOpenBlock(kind string, block map[string]any) (int64, []byte) {
	var out []byte
	if m.messBlockOpen {
		out = append(out, m.gemMessCloseBlock(m.messBlockIdx)...)
	}
	idx := m.chatAlloc()
	m.messBlockIdx, m.messBlockOpen = idx, true
	m.blockStarted[idx] = true
	m.blockOrder = append(m.blockOrder, idx)
	block["type"] = kind
	return idx, append(out, EncodeFrame("content_block_start", map[string]any{
		"type": "content_block_start", "index": idx, "content_block": block,
	})...)
}

// gemMessCloseBlock 关闭指定块（幂等：重复调用不重发 `content_block_stop`）。
func (m *StreamMapper) gemMessCloseBlock(idx int64) []byte {
	if m.blockStopped[idx] {
		return nil
	}
	m.blockStopped[idx] = true
	if m.messBlockOpen && m.messBlockIdx == idx {
		m.messBlockOpen = false
	}
	return EncodeFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
}

// gemMessThinking 思考增量：独立的 thinking 块（**不写 signature_delta**：gemini
// 没有 Anthropic 的签名通道，凭空造一个会让客户端回传时被拒）。
func (m *StreamMapper) gemMessThinking(text string) []byte {
	idx := m.messBlockIdx
	var out []byte
	if !m.messBlockOpen || m.messBlockKind != kindThinking {
		var head []byte
		idx, head = m.gemMessOpenBlock(kindThinking, map[string]any{"thinking": ""})
		out = append(out, head...)
		m.messBlockKind = kindThinking
	}
	return append(out, EncodeFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": idx,
		"delta": map[string]any{"type": "thinking_delta", "thinking": text},
	})...)
}

// gemMessText 正文增量：独立的 text 块（同 thinking：切换块时才 start）。
func (m *StreamMapper) gemMessText(text string) []byte {
	idx := m.messBlockIdx
	var out []byte
	if !m.messBlockOpen || m.messBlockKind != kindText {
		var head []byte
		idx, head = m.gemMessOpenBlock(kindText, map[string]any{"text": ""})
		out = append(out, head...)
		m.messBlockKind = kindText
	}
	return append(out, EncodeFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": idx,
		"delta": map[string]any{"type": "text_delta", "text": text},
	})...)
}

// gemMessToolUse 一个 functionCall → tool_use 块。
//
// gemini 的 functionCall 是**完整对象**（无分片、无 index）⇒ `content_block_start`
// 先给 `input:{}`，紧接着一个 `input_json_delta` 交付全量参数（与 chat 目标面的
// 「分片 → 合并」相反，这里只有一次）。块 id 用 `call_<n>`（唯一分配器
// `geminiCallID`，与非流式同源）。
//
// 每个 functionCall **各占一块**（不同于 text/thinking 的「同 kind 续用」）：
// Anthropic 一个 tool_use 块只承载一个调用。
func (m *StreamMapper) gemMessToolUse(p geminiPart) []byte {
	// id 由**唯一**的槽位分配器给（`call_<n>`，与非流式同源）。
	_, id := m.gemToolSlot.next()
	idx, out := m.gemMessOpenBlock(kindToolUse, map[string]any{
		"id": id, "name": p.fnName, "input": map[string]any{},
	})
	// 块一开就换 kind ⇒ 下一个 text/thinking 会自动开新块（不续用工具块）。
	m.messBlockKind = kindToolUse
	m.fcNames[idx] = p.fnName
	m.fcIDs[idx] = id
	m.argsByIndex[idx] = p.fnArgs
	return append(out, EncodeFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": idx,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": p.fnArgs},
	})...)
}

// geminiMessClientTerminal mess 客户端终态：未闭合块补 `content_block_stop`
// （`closeOpenBlocks`，按 index 升序）→ `message_delta{stop_reason, stop_sequence,
// usage}` → `message_stop`。首行 `m.done` 守卫 + 置位 ⇒ 上游发不发 finishReason
// 都**恰好一次**（`Finish()` 的 EOF 收尾共用本出口）。
func (m *StreamMapper) geminiMessClientTerminal() []byte {
	if m.done {
		return nil
	}
	m.done = true
	stop, drop := geminiStopToMess(m.reason, len(m.fcIDs) > 0)
	if m.blocked {
		// `promptFeedback.blockReason`（0 候选）：没有 finishReason 可查表，语义由
		// 拦截事实本身决定 ⇒ refusal（与非流式 `messToGeminiResponse` 同口径），
		// 且**不**再计 finishReason 族键（拦截不是「未知枚举」）。
		stop, drop = "refusal", ""
	}
	if drop != "" {
		noteRespDrop(m.dir, drop)
	}
	out := m.closeOpenBlocks()
	out = append(out, EncodeFrame("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason": stop,
			// gemini 不下发停在哪条 stopSequence 上 ⇒ 恒 null（不发明）。
			"stop_sequence": nil,
		},
		// 终值口径：net input + cached + 输出含 thoughts（`messUsageOf` 是字段集合
		// 的唯一实现；`m.chatUsage()` 的四分量由 `geminiChatUsageApply` 逐字段覆盖）。
		"usage": messUsageOf(m.chatUsage(), m.dir),
	})...)
	return append(out, EncodeFrame("message_stop", map[string]any{"type": "message_stop"})...)
}

// gemMessError 上游错误帧（`{"error":{...}}`）→ mess 的 `error` 事件。
//
// gemini 的错误信封与 OpenAI 同形（`{"error":{"code","message","status"}}`）。
// **不把上游 message 原文透给客户端**（根 AGENTS.md 反模式 #7）：只给固定文案 +
// 上游 status 作 error.type（枚举词，不含用户数据）。
func (m *StreamMapper) gemMessError(raw []byte) ([]byte, bool) {
	if !gjson.GetBytes(raw, "error").Exists() {
		return nil, false
	}
	m.done = true
	status := gjson.GetBytes(raw, "error.status").String()
	if status == "" {
		status = "upstream_error"
	}
	return EncodeFrame("error", map[string]any{
		"type": "error",
		"error": map[string]any{
			"type": status, "message": "upstream rejected request",
		},
	}), true
}
