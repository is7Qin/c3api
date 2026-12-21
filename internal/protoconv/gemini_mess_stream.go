// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import "encoding/json"

// mapMessToGemini Anthropic Messages 的 SSE 事件 → Gemini GenerateContentResponse
// 的**裸 JSON 对象**字节（spec gemini-to-mess §4.4）。
//
// `MapMessages` 接收归一后的事件名，处理终态并将其余事件分派到这里。帧边界（SSE
// `data:` 行 / JSON 数组分隔符）由 proxy 的 `geminiFrameWriter` 决定，与本映射
// 无关——"同一份帧字节两种编码"不能耦合。
//
// 事件面（8 类，其余一律丢弃不计数——事件名由上游控制，拼进计数键会让包级
// 计数表无界，见 dropsink.go 的固定键纪律）：
//
//	message_start             → 收 model + usage（net 三字段入库后立刻合成 gross）
//	content_block_start       → tool_use 建槽 / thinking 记 thought 位，不产帧
//	content_block_delta       → text_delta / thinking_delta 产文本帧；
//	                            input_json_delta 累积；signature_delta、citations_delta 只计数
//	content_block_stop        → redacted_thinking 计数，不产帧
//	message_delta             → 吸收 stop_reason（查 messStopToGemini）+ usage，不产帧
//	message_stop              → 终止帧（geminiChatFinish，恰好一次）
//	ping                      → 忽略
//	error                     → 计数 + m.done（不发明信封）
func (m *StreamMapper) mapMessToGemini(name string, ev map[string]any) ([]byte, bool) {
	switch name {
	case "message_start":
		msg, ok := ev["message"].(map[string]any)
		if !ok || msg == nil {
			return nil, true
		}
		if model, ok := str(msg, "model"); ok && m.model == "" {
			m.model = model
		}
		if u, ok := msg["usage"].(map[string]any); ok && u != nil {
			// mess 的 `input_tokens` 是 **net**（cache_read/cache_creation 另计）；
			// gemini 的 `promptTokenCount` 必须是 **gross**。合成点放在**吸入处**
			// 而不是出口：出口（geminiChatFinish / geminiUsageMetadata）因此零
			// 改动，两个既有 gemini 方向的行为也不受任何影响（A8）。
			m.setMessUsage(u)
			m.it = respInputGross(m.it, m.cached, m.cacheCreate)
		}
		return nil, true
	case "content_block_start":
		block, ok := ev["content_block"].(map[string]any)
		if !ok || block == nil {
			return nil, true
		}
		typ, _ := str(block, "type")
		switch typ {
		case "tool_use":
			// gemini 的 functionCall 是完整对象（无 index）⇒ 只能攒到终止帧一次性
			// 给出；槽键 = Mess 的 content index（并行调用按 index 归并，终端帧再按
			// key 升序输出）。
			b := m.geminiRespToolSlot(intOr0(ev, "index"))
			// `tool_use.id` 在 gemini 的 functionCall 里没有载体（请求面按 name +
			// 出现序回配）⇒ 丢弃必须**可见**。非流式（`messToolUseToGeminiPart`）
			// 一直计这个键，流式漏了会让同方向同一响应在 `:generateContent` 与
			// `:streamGenerateContent` 两面的 `drops` 对不上（P7 评审 Important）。
			// 键属既有 31 集，A12 的分母不变。
			if id, ok := str(block, "id"); ok && id != "" {
				noteRespDrop(m.dir, "tool_call_id")
			}
			if name, ok := str(block, "name"); ok && name != "" {
				b.name = name
			}
			// 非规范但合法的上游：可能在 start 就给**全量** `input`（官方形态是
			// start 给空对象、正文走 input_json_delta）。只认**非空对象**——`{}`
			// 是官方 start 形态，不能因此压掉后续 delta。有此回落时置 `argsDone`，
			// 终止帧 args 与 delta 累积路径逐字一致（否则同一上游响应在两个
			// 端点上参数会不同，且不可见）。
			if in, ok := block["input"].(map[string]any); ok {
				if len(in) > 0 && b.args == "" {
					if raw, err := json.Marshal(in); err == nil {
						b.args = string(raw)
						b.argsDone = true
					}
				}
			} else if _, exists := block["input"]; exists && b.args == "" {
				// 非对象 input：官方 tool_use.input 必须是对象 ⇒ 计一次
				// （与非流式 `messToolUseToGeminiPart` 同口径）。
				noteRespDrop(m.dir, "tool_arguments_nonjson")
			}
		case "thinking":
			// 记 thought 位：非规范上游可能把思考正文发成 text_delta（而不是
			// thinking_delta），该位让 delta 分支仍能标成 thought:true。
			m.gemThoughtIdx = append(m.gemThoughtIdx, intOr0(ev, "index"))
		case "redacted_thinking":
			// 加密块没有 delta：stop 时计数一次（此处只登记 index）。
			m.gemRedacted = append(m.gemRedacted, intOr0(ev, "index"))
		}
		return nil, true
	case "content_block_delta":
		delta, ok := ev["delta"].(map[string]any)
		if !ok || delta == nil {
			return nil, true
		}
		typ, _ := str(delta, "type")
		switch typ {
		case "text_delta":
			d, _ := str(delta, "text")
			if d == "" {
				return nil, true
			}
			if m.gemMessThoughtBlock(intOr0(ev, "index")) {
				return m.geminiPartFrame(map[string]any{"text": d, "thought": true})
			}
			return m.geminiPartFrame(map[string]any{"text": d})
		case "thinking_delta":
			d, _ := str(delta, "thinking")
			if d == "" {
				return nil, true
			}
			return m.geminiPartFrame(map[string]any{"text": d, "thought": true})
		case "input_json_delta":
			// partial_json 是分片，攒到终止帧一次性给出（与 chat/resp 源同口径）。
			if d, ok := str(delta, "partial_json"); ok && d != "" {
				b := m.geminiRespToolSlot(intOr0(ev, "index"))
				if b.argsDone {
					// 权威 args 已到（`content_block_start.input` 已给全量对象，
					// 之后仍来分片的非规范上游）：不再拼接，否则会把权威值拼坏。
					// 丢弃必须可见——与 T2a 的同形先例
					// （`gemini_resp_stream.go` 的 function_call_arguments.delta）
					// 同键同口径。
					noteRespDrop(m.dir, "frame_after_terminal")
					return nil, true
				}
				b.args += d
			}
			return nil, true
		case "signature_delta":
			// 签名在 gemini 的响应面没有载体（thoughtSignature 是请求面的客户端
			// 位，回放上游签名会把它当成客户端生成的完整性凭据）⇒ 只计数。
			// 不累积：没有消费者，攒起来是死状态。
			if d, ok := str(delta, "signature"); ok && d != "" {
				noteRespDrop(m.dir, string(geminiUnsupThoughtSignature))
			}
			return nil, true
		case "citations_delta":
			// gemini 的 part 没有引文通道 ⇒ 计数（每帧一条，与"每次丢弃可见"同口径）。
			noteRespDrop(m.dir, string(geminiUnsupCitations))
			return nil, true
		}
		return nil, true
	case "content_block_stop":
		m.dropRedactedAt(intOr0(ev, "index"))
		// tool_use 槽无需收尾：args 已累积在槽里，终止帧统一输出（geminiChatFinish
		// 负责把 args 分片解析成对象并按键升序输出）。
		return nil, true
	case "message_delta":
		if d, ok := ev["delta"].(map[string]any); ok && d != nil {
			if r, ok := str(d, "stop_reason"); ok && r != "" {
				// **不写** m.stopReason：geminiChatFinish 只在 gemFinish 为空时才过
				// chat 词表（geminiFinishReason），而 Mess 的 `max_tokens` /
				// `model_context_window_exceeded` 在那个词表里全掉 OTHER。
				m.gemFinish = messStopToGeminiFinish(r)
			}
		}
		if u, ok := ev["usage"].(map[string]any); ok && u != nil {
			m.absorbMessUsageGross(u)
		}
		return nil, true
	}
	return nil, true
}

// absorbMessUsageGross 吸收一帧**累计** usage（message_delta）并在同一步把 it
// 合成 gross。
//
// 关键点（A8 的变异靶）：`message_start` 已经把 m.it 合成过一次 gross，而
// `mergeMessUsage` 只在帧里**带** `input_tokens` 时才覆盖它 ⇒ 累计帧不带该键时
// 必须先反推回净额，否则下面的 gross 合成会把 cache 分量加第二次。
// `m.ot` 必须显式补：mergeMessUsage **不碰** output_tokens，独立使用时漏了它就没有输出计数。
func (m *StreamMapper) absorbMessUsageGross(u map[string]any) {
	if _, ok := u["input_tokens"]; !ok {
		m.it = respInputNet(m.it, m.cached, m.cacheCreate)
	}
	m.mergeMessUsage(u)
	m.ot = intOr0(u, "output_tokens")
	m.it = respInputGross(m.it, m.cached, m.cacheCreate)
}

// gemMessThoughtBlock 该 content index 是否是 thinking 块（content_block_start 记的
// thought 位）。只服务于"思考正文被发成 text_delta"的非规范上游。
func (m *StreamMapper) gemMessThoughtBlock(index int64) bool {
	for _, i := range m.gemThoughtIdx {
		if i == index {
			return true
		}
	}
	return false
}

// dropRedactedAt redacted_thinking 的 stop 事件：计数一次并从登记表移除
// （重复的 stop 不重复计数）。
func (m *StreamMapper) dropRedactedAt(index int64) {
	for i, idx := range m.gemRedacted {
		if idx != index {
			continue
		}
		m.gemRedacted = append(m.gemRedacted[:i], m.gemRedacted[i+1:]...)
		// 键复用既有字面（mess→chat 方向的同一事件值，§4.5）。
		noteRespDrop(m.dir, "redacted_thinking")
		return
	}
}
