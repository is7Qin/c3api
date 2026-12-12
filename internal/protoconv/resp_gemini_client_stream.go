// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"github.com/tidwall/gjson"
)

// gemini 上游 → Responses 客户端的流式面（spec resp-mess-to-gemini §4.6.1，T3-1）。
//
// 帧契约与 chat 目标面同源（gemini 的流是「每帧一个完整 GenerateContentResponse」、
// 无 `event:` 行、无 `[DONE]`），但**事件词汇是 Responses 的**：`response.created`
// → 每项 `response.output_item.added` → 增量 delta → 终态逐项
// `response.output_item.done` → `response.completed`。
//
// 三个必须靠状态才成立的点：
//  1. `response.created` **懒发**（首帧才发，`chat_stream.go` 的 chatStart 口径）：
//     零内容的上游流不该先给客户端一个空信封再补终态；
//  2. `output_item.added` 每发一次就 append 到 `m.gemRespItems`——`Finish()` 的
//     EOF 收尾**只回放这张表**补 done（等到 `Finish()` 再统计会漏掉没有 added 的项）；
//  3. 终态恰好一次（`m.done` + `geminiRespClientTerminal` 的首行守卫）。

// gemRespStreamItem resp 输出项的流式累积状态（`added` 时登记，delta 时累积，
// 终态时**由本状态**重建 done 帧与 `response.completed` 的 output[]）。
//
// 为什么不把最终 item 直接存进 map：text/arguments 是**增量**拼接的，存 map 就得
// 每帧重写字符串；存累积值则终态只构造一次（且流式与非流式的 item 形状由
// `geminiRespDoneItem` 单点保证一致）。
type gemRespStreamItem struct {
	index int64
	kind  string // reasoning / message / function_call
	id    string
	name  string // function_call 的函数名
	// text reasoning 的 summary 文本 / message 的正文 / function_call 的 arguments
	// （三者互斥，按 kind 解释；同 `chatToolBlock` 的复用口径）。
	text string
}

// mapGeminiSourceFrameResp 一个 gemini 帧 → Responses 帧序列（drop=true 丢弃该帧）。
func (m *StreamMapper) mapGeminiSourceFrameResp(data []byte) ([]byte, bool) {
	if m.done {
		// 终态已交付：其后帧一律丢弃，但**必须计数**（同包先例
		// `frame_after_terminal`）：静默丢会让「上游多发了东西」不可见。
		noteRespDrop(m.dir, geminiRespDropFrameAfterTerminal)
		return nil, true
	}
	raw := trimSpaceBytes(data)
	if len(raw) == 0 {
		return nil, true
	}
	if bytesEq(raw, "[DONE]") {
		// 不是 gemini 契约（非规范上游）：计 done_marker 后丢弃——透传会让客户端
		// 收到一条非法 JSON 的 data 行。
		noteRespDrop(m.dir, geminiRespDropDoneMarker)
		return nil, true
	}
	if !gjson.ValidBytes(raw) {
		noteRespDrop(m.dir, geminiRespDropFrameInvalidJSON)
		return nil, true
	}
	if out, ok := m.gemRespError(raw); ok {
		// 上游错误帧：不发明正常终态（不补 response.completed 的假成功），直接把
		// 失败交给客户端（`gemini_to_resp` 的 `response.failed` 先例）。
		return out, false
	}
	src := parseGeminiSource(raw, m.dir)
	if m.id == "" {
		// id 兜底：`resp_<responseId>`（缺 ⇒ `resp_gemini`），与
		// `gemini_chat_client_stream.go` 的 chat 兜底同口径（确定性、不随帧变）。
		m.id = geminiRespID(src)
	}
	if m.model == "" {
		m.model = src.modelVersion
	}
	// usageMetadata 是累计值：逐字段存在才覆盖（唯一实现 `geminiChatUsageApply`，
	// 本切片给它追加了 `m.gemThoughts`）。
	m.geminiChatUsageApply(src)
	if !src.hasCandidates {
		if src.blockReason != "" {
			// 上游拦下这轮（0 候选）：resp 面是「未完成 + 内容过滤」，empty output。
			// `m.blocked` 让终态出口走 incomplete/content_filter（而不是拿空的
			// `m.reason` 去查 finishReason 表得出 completed）。
			noteRespDrop(m.dir, geminiRespDropPromptFeedback)
			m.blocked = true
			return m.geminiRespClientTerminal(), false
		}
		return nil, true
	}
	out := m.geminiRespCandidateFrames(src)
	if m.stopReason != "" || m.gemRespFinished(src) {
		// `finishReason` 到达 ⇒ gemini 的天然结束标记，立刻交付终态（三帧序列的
		// 后半段）；`Finish()` 的 EOF 收尾走同一条出口，`m.done` 保证恰好一次。
		return append(out, m.geminiRespClientTerminal()...), false
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, false
}

// gemRespFinished 本帧是否带了 finishReason（写进 `m.reason`，gemini 词汇原样，
// 不做 chat 词表翻译）。
func (m *StreamMapper) gemRespFinished(src geminiSource) bool {
	fin := geminiCand0Finish(src)
	if fin == "" {
		return false
	}
	m.reason = fin
	return true
}

// geminiRespCandidateFrames candidates[0] 的增量帧。
//
// 多候选只取 `candidates[0]`（resp 客户端没有 `n` 载体），其余候选的**内容**丢弃、
// 计数 `candidates_nonzero`。计数点在**出现多候选的那一帧**（与本文件同族的 mess
// 叶 `gemMessCandidateFrames`、chat 叶口径一致）——不能挂在 `finishReason` 帧上：
// 上游可以在**非终帧**回多候选（末帧只留 1 个），那样 resp 面就漏计（B 侧评审）。
func (m *StreamMapper) geminiRespCandidateFrames(src geminiSource) []byte {
	if len(src.candidates) == 0 {
		return nil
	}
	if len(src.candidates) > 1 {
		noteRespDrop(m.dir, geminiRespDropCandidatesNonzero)
	}
	c := src.candidates[0]
	var out []byte
	// created 懒发：首帧有内容（或显式 finish）时才给信封。
	out = append(out, m.gemRespCreated()...)
	for _, p := range c.parts {
		switch {
		case p.fnName != "":
			out = append(out, m.gemRespFunctionCall(p)...)
		case p.text != "" && p.thought:
			out = append(out, m.gemRespDelta("reasoning", p.text)...)
		case p.text != "":
			out = append(out, m.gemRespDelta("message", p.text)...)
		case p.unsupported != "":
			noteRespDrop(m.dir, p.unsupported)
		}
	}
	if c.finish != "" {
		m.reason = c.finish
	}
	return out
}

// gemRespCreated `response.created`（懒发一次）。信封字段与终态 `response.completed`
// 的 response 对象同构（id/object/model/status/output/usage），顺序无关（map 序列化
// 后由 encoding/json 按键名排序）。
func (m *StreamMapper) gemRespCreated() []byte {
	if m.started {
		return nil
	}
	m.started = true
	return EncodeFrame("response.created", map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id": m.id, "object": "response", "created_at": 0,
			"status": "in_progress", "model": m.model,
			"output": []any{}, "usage": nil,
		},
	})
}

// gemRespItem 按 kind 找到（或登记）resp 输出项。
//
// reasoning / message 各最多一项（gemini 的 thought 段与正文段在 Anthropic/OpenAI
// 语义里都是一个块）；function_call 每次调用一项。`added` 帧只在**首次**登记时发。
func (m *StreamMapper) gemRespItem(kind string) (*gemRespStreamItem, bool) {
	for _, it := range m.gemRespItems {
		if it.kind == kind {
			return it, false
		}
	}
	index := int64(len(m.gemRespItems))
	base := geminiItemBaseFromID(m.id)
	it := &gemRespStreamItem{index: index, kind: kind}
	switch kind {
	case "reasoning":
		it.id = respItemID("rs_", base, 0)
	case "message":
		it.id = respItemID("msg_", base, 0)
	default:
		it.id = respItemID("fc_", base, 0)
	}
	m.gemRespItems = append(m.gemRespItems, it)
	return it, true
}

// gemRespDelta 一项文本增量：reasoning → `response.reasoning_summary_text.delta`；
// message → `response.output_text.delta`。首帧顺带发该 item 的
// `response.output_item.added`（顺序：added → delta）。
func (m *StreamMapper) gemRespDelta(kind, text string) []byte {
	it, added := m.gemRespItem(kind)
	it.text += text
	var out []byte
	if added {
		out = append(out, EncodeFrame("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": it.index,
			"item": gemRespItemOf(it, "in_progress"),
		})...)
	}
	if kind == "reasoning" {
		out = append(out, EncodeFrame("response.reasoning_summary_text.delta", map[string]any{
			"type": "response.reasoning_summary_text.delta", "item_id": it.id,
			"output_index": it.index, "summary_index": 0, "delta": text,
		})...)
		return out
	}
	return append(out, EncodeFrame("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": it.id,
		"output_index": it.index, "content_index": 0, "delta": text,
	})...)
}

// gemRespFunctionCall 一个 functionCall → `output_item.added` +
// `function_call_arguments.delta`（gemini 无分片 ⇒ 一次给全量参数；resp 客户端按
// `arguments` 累积，一次给全与多次给等价）。
func (m *StreamMapper) gemRespFunctionCall(p geminiPart) []byte {
	index := int64(len(m.gemRespItems))
	base := geminiItemBaseFromID(m.id)
	callID := geminiCallID(index)
	m.gemRespItems = append(m.gemRespItems, &gemRespStreamItem{
		index: index, kind: "function_call", id: respItemID("fc_", base, index),
		name: p.fnName, text: p.fnArgs,
	})
	it := m.gemRespItems[len(m.gemRespItems)-1]
	out := EncodeFrame("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": index,
		"item": map[string]any{
			"id": it.id, "type": "function_call", "status": "in_progress",
			"call_id": callID, "name": it.name, "arguments": "",
		},
	})
	return append(out, EncodeFrame("response.function_call_arguments.delta", map[string]any{
		"type": "response.function_call_arguments.delta", "item_id": it.id,
		"output_index": index, "delta": p.fnArgs,
	})...)
}

// gemRespItemOf 累积状态 → resp item 对象（`added` 与 `done` 共用同一形状，
// status 由调用方给）。
func gemRespItemOf(it *gemRespStreamItem, status string) map[string]any {
	switch it.kind {
	case "reasoning":
		summary := []any{}
		if it.text != "" {
			summary = append(summary, map[string]any{"type": "summary_text", "text": it.text})
		}
		return map[string]any{"id": it.id, "type": "reasoning", "status": status, "summary": summary}
	case "function_call":
		callID := geminiCallID(it.index)
		return map[string]any{
			"id": it.id, "type": "function_call", "status": status,
			"call_id": callID, "name": it.name, "arguments": it.text,
		}
	}
	return map[string]any{
		"id": it.id, "type": "message", "status": status, "role": "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": it.text, "annotations": []any{}}},
	}
}

// geminiRespClientTerminal resp 客户端终态：逐项 `response.output_item.done`
// （顺序与 `added` 一致）+ `response.completed`。首行 `m.done` 守卫 + 置位 ⇒
// 上游发不发 finishReason 都**恰好一次**（`Finish()` 的 EOF 收尾共用本出口）。
//
// `status` / `incomplete_details` 走 `geminiFinishToResp`（唯一表 `geminiFinishRows`
// 的 resp 两列投影）；
// `m.reason` 为空（流被截断、上游没给停因）⇒ completed 且不计数。
func (m *StreamMapper) geminiRespClientTerminal() []byte {
	if m.done {
		return nil
	}
	m.done = true
	status, incomplete, drop := geminiFinishToResp(m.reason)
	if m.blocked {
		// `promptFeedback.blockReason`（0 候选）：没有 finishReason 可查表，语义由
		// 拦截事实本身决定 ⇒ incomplete/content_filter（与非流式 `geminiToRespResponse`
		// 同口径），且**不**再计 finishReason 族键（拦截不是「未知枚举」）。
		status, incomplete, drop = "incomplete", "content_filter", ""
	}
	if drop != "" {
		noteRespDrop(m.dir, drop)
	}
	var out []byte
	output := make([]any, 0, len(m.gemRespItems))
	for _, it := range m.gemRespItems {
		item := gemRespItemOf(it, "completed")
		output = append(output, item)
		out = append(out, EncodeFrame("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": it.index, "item": item,
		})...)
	}
	resp := map[string]any{
		"id": m.id, "object": "response", "created_at": 0, "status": status,
		"model": m.model, "output": output,
		// usage 与非流式同一个组合点（`geminiRespUsage`）：input 是 gross（含缓存），
		// output 含 thoughts，reasoning_tokens 单列（§4.6.1）。
		"usage": geminiRespUsage(m.it, m.cached, m.ot, m.gemThoughts),
	}
	if incomplete != "" {
		resp["incomplete_details"] = map[string]any{"reason": incomplete}
	}
	return append(out, EncodeFrame("response.completed", map[string]any{
		"type": "response.completed", "response": resp,
	})...)
}

// gemRespFailure resp 面的错误终态（`response.failed`）。**不**发明成功终态：
// 上游给的是错误就发 failed 并置 `m.done`（同 `resp_mess.go` 的既有口径）。
func (m *StreamMapper) gemRespFailure(code, msg string) []byte {
	if m.done {
		return nil
	}
	m.done = true
	return EncodeFrame("response.failed", map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id": m.id, "object": "response", "created_at": 0, "status": "failed",
			"model": m.model, "output": []any{},
			"error": map[string]any{"code": code, "message": msg},
		},
	})
}

// gemRespError 上游错误帧（`{"error":{...}}`）→ resp `response.failed`。
//
// gemini 的错误帧是 `{"error":{"code":…,"message":…,"status":…}}`（与 OpenAI 的错误
// 信封同形）。**不把上游 message 原文透给客户端**（根 AGENTS.md 反模式 #7）：只给
// 固定文案 + 上游 status 作为 code（status 是枚举词，不含用户数据）。
func (m *StreamMapper) gemRespError(raw []byte) ([]byte, bool) {
	if !gjson.GetBytes(raw, "error").Exists() {
		return nil, false
	}
	status := gjson.GetBytes(raw, "error.status").String()
	if status == "" {
		status = "upstream_error"
	}
	return m.gemRespFailure(status, "upstream rejected request"), true
}
