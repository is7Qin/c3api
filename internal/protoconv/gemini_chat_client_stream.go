// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"github.com/tidwall/gjson"
)

// gemini 上游 → chat 客户端的流式面（spec chat-to-gemini §4.6）。
//
// 帧契约与既有 chat 目标方向都不同：gemini 的流是**每帧一个完整
// GenerateContentResponse**、无 `event:` 行、无 `[DONE]`、无 type 字段——故不能
// 走 `Map` 的缺名帧推断，也不能并进 chat 源的 `mapChatChunk`（那是"上游发 chat
// chunk"）。`Map` 用 `m.dir.Target() == domain.FormatGemini` 前置分派到本文件。
//
// 终态：`finishReason` 到达时（gemini 的天然结束标记）与正常 EOF（`Finish()`）共用
// `geminiChatClientTerminal`，靠 `m.done` 保证**恰好一次**三帧序列：
//
//	finish 帧（choices[].finish_reason）→ usage-only 帧（choices:[]）→ `data: [DONE]`
//
// 与既有 chat 目标契约（`chat_mess.go` 的 message_delta 收尾）逐帧同形。

// mapGeminiSourceFrame 一个 gemini 帧 → chat 帧序列（drop=true 丢弃该帧）。
func (m *StreamMapper) mapGeminiSourceFrame(data []byte) ([]byte, bool) {
	if m.done {
		// 终态已交付：其后帧一律丢弃（不产出第二条 finish / usage），但**必须计数**
		// （同包先例 `gemini_chat_stream.go`/`gemini_resp_stream.go` 的
		// `frame_after_terminal`）：静默丢会让「上游多发了东西」在线上不可见。
		noteRespDrop(m.dir, geminiRespDropFrameAfterTerminal)
		return nil, true
	}
	raw := trimSpaceBytes(data)
	if len(raw) == 0 {
		return nil, true
	}
	// `[DONE]` 不是 gemini 契约（非规范上游）：计数后丢弃——把它透传成 chat 帧
	// 会让客户端看到一条非法 JSON 的 data 行。
	if bytesEq(raw, "[DONE]") {
		noteRespDrop(m.dir, geminiRespDropDoneMarker)
		return nil, true
	}
	if !gjson.ValidBytes(raw) {
		// 非法 JSON 帧：不能透传（会把垃圾塞进客户端的 data 行），但必须归因。
		noteRespDrop(m.dir, geminiRespDropFrameInvalidJSON)
		return nil, true
	}
	src := parseGeminiSource(raw, m.dir)
	if m.id == "" {
		if id := gjson.GetBytes(raw, "responseId").String(); id != "" {
			m.id = id
		} else {
			m.id = "chatcmpl-gemini"
		}
	}
	if m.model == "" {
		m.model = src.modelVersion
	}
	// usageMetadata 是**累计值**：逐字段存在才覆盖（早帧缺
	// cachedContentTokenCount 不得把已见到命中清零，末帧只回 prompt 也不得把
	// 已见到输出清零）——唯一实现见 `geminiChatUsageApply`。
	m.geminiChatUsageApply(src)
	if !src.hasCandidates {
		if src.blockReason != "" {
			noteRespDrop(m.dir, geminiRespDropPromptFeedback)
			m.stopReason = "content_filter"
			return m.geminiChatClientTerminal(), false
		}
		return nil, true
	}
	out := m.geminiCandidateFrames(src)
	if m.stopReason != "" {
		// 该帧带了（末个候选的）finishReason ⇒ 天然结束标记，立刻交付终态。
		return append(out, m.geminiChatClientTerminal()...), false
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, false
}

// geminiCandidateFrames 逐候选产出增量帧（多候选按 `index` 映射 choices[].index）。
//
// 停因写进 `m.stopReason`（chat 词），终端帧一次交付——**不在增量帧里写
// finish_reason**（否则客户端会认为每条内容帧都是一轮的结束）。
func (m *StreamMapper) geminiCandidateFrames(src geminiSource) []byte {
	var out []byte
	for _, c := range src.candidates {
		m.noteCandidate(c.index)
		for _, p := range c.parts {
			switch {
			case p.fnName != "":
				out = append(out, m.geminiToolCallFrames(c.index, p)...)
			case p.text != "" && p.thought:
				out = append(out, m.chatFrameAt(c.index, map[string]any{"reasoning_content": p.text}, nil, nil)...)
			case p.text != "":
				out = append(out, m.chatFrameAt(c.index, map[string]any{"content": p.text}, nil, nil)...)
			case p.unsupported != "":
				noteRespDrop(m.dir, p.unsupported)
			}
		}
		if c.finish != "" {
			m.stopReason = geminiChatFinishOf(c.finish, m.dir, m.hasToolCalls())
		}
	}
	return out
}

// geminiToolCallFrames 一个 functionCall → 两帧 chat 工具分片（与既有 chat 目标
// 契约一致）：首帧声明 `tool_calls[{index,id,type,function:{name,arguments:""}}]`，
// 次帧交付**完整** arguments。gemini 的 functionCall 无分片，故"完整对象→分片"
// 的拆分只在本次调用内发生。
func (m *StreamMapper) geminiToolCallFrames(choice int64, p geminiPart) []byte {
	index, id := m.gemToolSlot.next()
	start := m.chatFrameAt(choice, map[string]any{"tool_calls": []any{map[string]any{
		"index": index, "id": id, "type": "function",
		"function": map[string]any{"name": p.fnName, "arguments": ""},
	}}}, nil, nil)
	args := p.fnArgs
	if args == "" {
		args = "{}"
	}
	return append(start, m.chatFrameAt(choice, map[string]any{"tool_calls": []any{map[string]any{
		"index": index, "function": map[string]any{"arguments": args},
	}}}, nil, nil)...)
}

// hasToolCalls 本流是否已产出过工具分片（决定停因是否写 tool_calls）。
func (m *StreamMapper) hasToolCalls() bool { return m.gemToolSlot.n > 0 }

// noteCandidate 记录出现过的候选 index（终态按出现序逐个收尾）。
func (m *StreamMapper) noteCandidate(index int64) {
	for _, v := range m.gemCand {
		if v == index {
			return
		}
	}
	m.gemCand = append(m.gemCand, index)
}

// geminiChatClientTerminal 终态三帧序列（finish → usage-only → `[DONE]`），
// 恰好一次（`m.done`）。
func (m *StreamMapper) geminiChatClientTerminal() []byte {
	if m.done {
		return nil
	}
	m.done = true
	reason := m.stopReason
	if reason == "" {
		// EOF 收尾且上游从未给停因：按正常结束落 stop（不冒充 content_filter）。
		reason = "stop"
	}
	cands := m.gemCand
	if len(cands) == 0 {
		cands = []int64{0}
	}
	var out []byte
	for _, idx := range cands {
		out = append(out, m.chatFrameAt(idx, map[string]any{}, reason, nil)...)
	}
	out = append(out, m.chatUsageOnlyFrameAt(geminiChatUsageMap(m.chatUsage()))...)
	return append(out, []byte("data: [DONE]\n\n")...)
}

// chatFrameAt chat chunk 帧（可指定 choices[].index）。
//
// 与既有 `chatFrame`（`chat_resp.go`，index 恒 0）的差别只有 index 一项：多候选
// 是 gemini 独有的形态（`candidateCount`），chat 目标的既有两方向不产生多候选，
// 故不改 `chatFrame` 的签名（既有方向字节零变化）。
func (m *StreamMapper) chatFrameAt(index int64, delta map[string]any, finish, usage any) []byte {
	c := map[string]any{
		"id":      m.id,
		"object":  "chat.completion.chunk",
		"created": m.created,
		"model":   m.model,
		"choices": []any{map[string]any{"index": index, "delta": delta, "finish_reason": finish}},
	}
	if usage != nil {
		c["usage"] = usage
	}
	return EncodeFrame("", c)
}

// chatUsageOnlyFrameAt include_usage 的单独帧（choices 为空，只含 usage）。
func (m *StreamMapper) chatUsageOnlyFrameAt(usage any) []byte {
	return EncodeFrame("", map[string]any{
		"id":      m.id,
		"object":  "chat.completion.chunk",
		"created": m.created,
		"model":   m.model,
		"choices": []any{},
		"usage":   usage,
	})
}

// trimSpaceBytes 去两端 ASCII 空白（帧数据可能带行尾空格；不引 bytes 包）。
func trimSpaceBytes(b []byte) []byte {
	i, j := 0, len(b)
	for i < j && isSpaceByte(b[i]) {
		i++
	}
	for j > i && isSpaceByte(b[j-1]) {
		j--
	}
	return b[i:j]
}

// isSpaceByte SSE 里可能出现的空白（空格 / CR / LF / TAB）。
func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\r' || c == '\n' || c == '\t'
}
