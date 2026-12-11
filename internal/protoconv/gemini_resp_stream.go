// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import "encoding/json"

// mapRespToGemini OpenAI Responses 的 SSE 事件 → Gemini GenerateContentResponse
// 的**裸 JSON 对象**字节（spec gemini-to-resp §4.6）。
//
// 帧边界（SSE `data:` 行 / JSON 数组分隔符）由 proxy 的 T1 写出层
// （`geminiFrameWriter`）决定，与本映射无关——"同一份帧字节两种编码"不能耦合
// （§4.6 末段：数组模式收尾零改动）。
//
// 事件面（12 类，其余一律丢弃不计数——事件名由上游控制，拼进计数键会让包级
// 计数表无界，见 dropsink.go 的固定键纪律）：
//
//	response.created                      → 记 model
//	response.output_text.delta            → text part 帧
//	response.refusal.delta                → 计数 + 文本照发（与 §4.4 同口径）
//	response.reasoning_summary_text.delta → thought:true part 帧
//	response.reasoning_text.delta         → thought:true part 帧
//	response.output_item.added            → function_call 槽（键 = output_index）
//	response.function_call_arguments.delta→ 累积
//	response.function_call_arguments.done → **权威 args**
//	response.output_item.done             → args 兜底
//	response.completed / response.incomplete → 终止帧（geminiChatFinish）
//	response.failed                       → 计数 + m.done（不补假成功终态）
func (m *StreamMapper) mapRespToGemini(name string, data []byte) ([]byte, bool) {
	if m.done {
		noteRespDrop(m.dir, "frame_after_terminal")
		return nil, true
	}
	ev, err := decodeObj(data)
	if err != nil {
		return nil, true
	}
	typ, _ := str(ev, "type")
	if typ == "" {
		typ = name // 缺 type 字段的非规范帧：回落到 event: 名
	}
	switch typ {
	case "response.created":
		if r, ok := ev["response"].(map[string]any); ok && r != nil && m.model == "" {
			if model, ok := str(r, "model"); ok {
				m.model = model
			}
		}
		return nil, true
	case "response.output_text.delta":
		if d, ok := str(ev, "delta"); ok && d != "" {
			return m.geminiPartFrame(map[string]any{"text": d})
		}
		return nil, true
	case "response.refusal.delta":
		if d, ok := str(ev, "delta"); ok && d != "" {
			// gemini 的 part 没有 refusal 载体：拒答文本走 text 通道（内容不丢），
			// 但必须让"这是拒答"这件事可见（与 §4.4 的 refusal 计数同键）。
			noteRespDrop(m.dir, "refusal")
			return m.geminiPartFrame(map[string]any{"text": d})
		}
		return nil, true
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if d, ok := str(ev, "delta"); ok && d != "" {
			return m.geminiPartFrame(map[string]any{"text": d, "thought": true})
		}
		return nil, true
	case "response.output_item.added":
		item, ok := ev["item"].(map[string]any)
		if !ok || item == nil {
			return nil, true
		}
		if t, _ := str(item, "type"); t != "function_call" {
			return nil, true
		}
		b := m.geminiRespToolSlot(intOr0Item(ev, item))
		if name, ok := str(item, "name"); ok && name != "" {
			b.name = name
		}
		return nil, true
	case "response.function_call_arguments.delta":
		if d, ok := str(ev, "delta"); ok && d != "" {
			b := m.geminiRespToolSlot(intOr0(ev, "output_index"))
			if b.argsDone {
				// 权威 args 已到（done 之后仍来 delta 的非规范上游）：不再拼接，
				// 否则会把权威值拼坏。
				noteRespDrop(m.dir, "frame_after_terminal")
				return nil, true
			}
			b.args += d
		}
		return nil, true
	case "response.function_call_arguments.done":
		b := m.geminiRespToolSlot(intOr0(ev, "output_index"))
		if a, ok := str(ev, "arguments"); ok {
			b.args = a // 权威值：覆盖已累积的分片
			b.argsDone = true
		}
		return nil, true
	case "response.output_item.done":
		item, ok := ev["item"].(map[string]any)
		if !ok || item == nil {
			return nil, true
		}
		if t, _ := str(item, "type"); t != "function_call" {
			return nil, true
		}
		b := m.geminiRespToolSlot(intOr0Item(ev, item))
		if name, ok := str(item, "name"); ok && name != "" {
			b.name = name
		}
		if !b.argsDone {
			// 兜底：只有分片（或一片都没收到）时用 item 的完整 arguments。
			if a, ok := str(item, "arguments"); ok && a != "" {
				b.args = a
			}
		}
		return nil, true
	case "response.completed":
		if r, ok := ev["response"].(map[string]any); ok && r != nil {
			m.absorbRespUsage(r)
		}
		// completed 的 finishReason 恒 STOP（status 已完成，没有 incomplete 原因）。
		m.gemFinish = "STOP"
		return m.geminiChatFinish(), false
	case "response.incomplete":
		if r, ok := ev["response"].(map[string]any); ok && r != nil {
			m.absorbRespUsage(r)
			reason := ""
			if d, ok := r["incomplete_details"].(map[string]any); ok && d != nil {
				reason, _ = str(d, "reason")
			}
			m.gemFinish = geminiFinishFromIncomplete(reason)
		} else {
			m.gemFinish = geminiFinishFromIncomplete("")
		}
		return m.geminiChatFinish(), false
	case "response.failed":
		// 上游宣告失败：**不**发明错误信封（流内错误的唯一写出点是 proxy 的
		// geminiWriteStreamError），也不伪造成功终态——置 m.done 后 Finish 不再
		// 补帧。与 T1 的 `error` 对象帧同口径（gemini_chat_stream.go:46-47）。
		noteRespDrop(m.dir, "stream_error_chunk")
		m.done = true
		return nil, true
	}
	return nil, true
}

// intOr0Item 事件帧里的 output_index：优先事件字段，缺失回落 item 内的 output_index。
func intOr0Item(ev, item map[string]any) int64 {
	if _, ok := ev["output_index"]; ok {
		return intOr0(ev, "output_index")
	}
	return intOr0(item, "output_index")
}

// geminiPartFrame 单个 part 的增量帧（candidates[0].content.parts 一个元素）。
func (m *StreamMapper) geminiPartFrame(part map[string]any) ([]byte, bool) {
	cand := map[string]any{
		"content": map[string]any{"parts": []any{part}, "role": "model"},
		"index":   0,
	}
	out := map[string]any{"candidates": []any{cand}}
	if m.model != "" {
		out["modelVersion"] = m.model
	}
	frame, err := json.Marshal(out)
	if err != nil {
		return nil, true
	}
	return frame, false
}

// absorbRespUsage Responses 的 usage → mapper 的累积用量（m.it **gross**：
// input_tokens 含缓存命中，与 gemini 的 promptTokenCount 同口径；计费面的
// usageTuple.it 是 net，两套口径不得混用）。
func (m *StreamMapper) absorbRespUsage(r map[string]any) {
	u, ok := r["usage"].(map[string]any)
	if !ok || u == nil {
		return
	}
	m.it = intOr0(u, "input_tokens")
	m.ot = intOr0(u, "output_tokens")
	m.cached = 0
	if d, ok := u["input_tokens_details"].(map[string]any); ok && d != nil {
		m.cached = intOr0(d, "cached_tokens")
	}
	if m.model == "" {
		if model, ok := str(r, "model"); ok {
			m.model = model
		}
	}
}

// geminiRespToolSlot 按**槽键**取/建工具调用槽（并行调用按槽键归并，终止帧再按
// key 升序输出——不能按到达序，否则并行响应会乱序）。
//
// 槽键由**源**决定：resp 源用 `output_index`（resp 事件里工具分片的归并维），
// mess 源用 content block 的 `index`（见 `gemini_mess_stream.go` 的 input_json_delta
// 分支）——两者语义相同（"这是哪一次调用"），但字段名不同，别把 `output_index`
// 写死进本函数的契约。
func (m *StreamMapper) geminiRespToolSlot(key int64) *geminiToolCall {
	if m.gemToolIdx == nil {
		m.gemToolIdx = make(map[int64]int)
	}
	if i, ok := m.gemToolIdx[key]; ok {
		return &m.gemTools[i]
	}
	m.gemTools = append(m.gemTools, geminiToolCall{key: key})
	m.gemToolIdx[key] = len(m.gemTools) - 1
	return &m.gemTools[len(m.gemTools)-1]
}
