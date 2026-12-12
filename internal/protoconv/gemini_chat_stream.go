// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"cmp"
	"encoding/json"
	"slices"
)

// geminiToolCall chat 分片工具调用在 gemini 目标的累积项。
//
// Gemini 的 `functionCall` 是**完整对象**（name + args，无 index、无 id），而 chat
// 的 tool_calls 是分片到达（首片带 id/name，之后只带 arguments 片段）⇒ 只能攒到
// 终止帧一次性给出（matrix D4 已记录的已知损耗）。与 mess/resp 目标的
// chatToolBlock 不同形（那里要块 index / item id / start 帧锚点），故独立一份
// 状态，**不并进 chatToolCall**（那会把三条目标协议的形状混成一个）。
type geminiToolCall struct {
	// key 调用在**源协议里的位置**（chat 源 = tool_calls[].index / 到达序；
	// resp 源 = output_index；mess 源 = content block 的 `index`）。终止帧按 key
	// 升序输出：Gemini 客户端按 parts
	// 顺序认"第几个调用"，并行调用的分片可能乱序到达（spec §4.6）。
	key  int64
	id   string // chat 的 call id（仅用于分片归并，不下发）
	name string
	args string
	// argsDone 源侧已给出**权威** args（resp 源的 `function_call_arguments.done`、
	// mess 源 `content_block_start.content_block.input` 的非空全量对象）：
	// 之后的 delta / output_item.done 一律不再覆盖（非规范上游乱序也要稳住）。
	argsDone bool
}

// mapChatChunkToGemini chat.completion.chunk → Gemini GenerateContentResponse
// 的**裸 JSON 对象**字节（不含 `data:` 行、不含数组分隔符）。
//
// 帧边界由 proxy 的 gemini 写出分支决定（SSE `?alt=sse` vs 官方 JSON 数组），
// mapper 只产对象——分隔符/`event:` 行不能出现在这里，否则"同一份帧字节两种
// 编码"会把两处语义耦合死（spec §5.4）。
//
// 判据与 chat 源两方向一致（chat 帧没有 event: 行、顶层没有 type）：`[DONE]`
// 是唯一显式终止标记；`error` 对象不在此处发明错误信封——流内错误帧的唯一
// 写出点是 proxy 的 `geminiWriteStreamError`（`gemini.go`，经
// `geminiFrameWriter` 编码），此处只丢弃并计数。
func (m *StreamMapper) mapChatChunkToGemini(data []byte) ([]byte, bool) {
	if m.done {
		// 终止帧已产出（[DONE] 或 Finish）：之后的帧一律丢弃并计数。
		noteRespDrop(m.dir, "frame_after_terminal")
		return nil, true
	}
	if string(data) == "[DONE]" {
		return m.geminiChatFinish(), false
	}
	ev, err := decodeObj(data)
	if err != nil {
		return nil, true
	}
	if e, ok := ev["error"].(map[string]any); ok && e != nil {
		noteRespDrop(m.dir, "stream_error_chunk")
		return nil, true
	}
	if model, ok := str(ev, "model"); ok && m.model == "" {
		m.model = model
	}
	hasUsage := false
	if u, ok := ev["usage"].(map[string]any); ok && u != nil {
		m.absorbChatUsage(u)
		hasUsage = true
	}
	choices, hasChoices := arr(ev, "choices")
	if !hasChoices || len(choices) == 0 {
		return nil, true
	}
	if len(choices) > 1 {
		for i := 1; i < len(choices); i++ {
			noteRespDrop(m.dir, "choices_nonzero")
		}
	}
	c, _ := choices[0].(map[string]any)
	if c == nil {
		return nil, true
	}
	parts := make([]any, 0, 2)
	if d, ok := c["delta"].(map[string]any); ok && d != nil {
		parts = m.geminiDeltaParts(d, parts)
	}
	// finish_reason 只**记录**、不产帧也不终止：标准帧序是 finish_reason → usage
	// （末帧）→ [DONE]，见到它就终止会丢掉紧随其后的真实用量；而在这里写
	// `finishReason`/`usageMetadata` 会产出**伪造的 0 用量**并让 finishReason 出现
	// 两次（P6 评审 #3）。`m.stopReason` 交给终止帧一次给出。
	if fr, ok := str(c, "finish_reason"); ok && fr != "" {
		m.stopReason = fr
	}
	if len(parts) == 0 && !hasUsage {
		return nil, true
	}
	cand := map[string]any{"index": 0}
	if len(parts) > 0 {
		// 空 `parts: []` 是客户端渲染不出东西的非法形态（非流式兜底也避免它）⇒
		// 无内容时整块省略 `content`，只留 index/usageMetadata（P6 评审 #4）。
		cand["content"] = map[string]any{"parts": parts, "role": "model"}
	}
	out := map[string]any{"candidates": []any{cand}}
	// usageMetadata 只在真有 token 时写：`{"totalTokenCount":0}` 会被客户端当作
	// 「本次调用零消耗」展示，而真实用量在终止帧（P6 评审 #3）。
	if hasUsage && m.it+m.ot > 0 {
		out["usageMetadata"] = geminiUsageMetadata(m.it, m.ot, m.cached)
	}
	if m.model != "" {
		out["modelVersion"] = m.model
	}
	frame, err := json.Marshal(out)
	if err != nil {
		return nil, true
	}
	return frame, false
}

// geminiDeltaParts 一个 delta → parts（thought → text → 工具调用累积）。
//
// 工具调用在这里**只累积不产帧**：gemini 的 functionCall 必须完整，分片写出去
// 会让客户端每次拿到一个残缺调用。
func (m *StreamMapper) geminiDeltaParts(d map[string]any, parts []any) []any {
	if t, ok := str(d, "reasoning_content"); ok && t != "" {
		parts = append(parts, map[string]any{"text": t, "thought": true})
	}
	if t, ok := str(d, "content"); ok && t != "" {
		parts = append(parts, map[string]any{"text": t})
	}
	if tcs, ok := arr(d, "tool_calls"); ok {
		for i, tc := range tcs {
			tcm, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			m.mergeGeminiToolCall(i, tcm)
		}
	}
	return parts
}

// mergeGeminiToolCall chat 工具分片归并（键序：id 扫列表 → index 表 → 新开块）。
// 归并规则与 chatToolCall 同语义（同一调用中途换 index / 迟到 id 都不许开新块），
// 但作用在 gemini 专属状态上——见 geminiToolCall 的注释。
func (m *StreamMapper) mergeGeminiToolCall(pos int, tcm map[string]any) {
	if m.gemToolIdx == nil {
		m.gemToolIdx = make(map[int64]int)
	}
	key := int64(pos)
	if _, ok := tcm["index"]; ok {
		key = intOr0(tcm, "index")
	}
	id, _ := str(tcm, "id")
	name, args := "", ""
	if fn, ok := tcm["function"].(map[string]any); ok && fn != nil {
		name, _ = str(fn, "name")
		args, _ = str(fn, "arguments")
	}
	bi := -1
	if id != "" {
		for i := range m.gemTools {
			if m.gemTools[i].id != "" && m.gemTools[i].id == id {
				bi = i
				break
			}
		}
	}
	if bi < 0 {
		if i, ok := m.gemToolIdx[key]; ok {
			bi = i
		}
	}
	if bi < 0 {
		m.gemTools = append(m.gemTools, geminiToolCall{key: key})
		bi = len(m.gemTools) - 1
	}
	b := &m.gemTools[bi]
	if id != "" {
		b.id = id
	}
	if name != "" {
		b.name = name
	}
	b.args += args
	m.gemToolIdx[key] = bi
}

// geminiToolOrder 工具调用的输出顺序：按 key 升序（稳定排序，同 key 保持到达
// 序）。有序输入下与「到达序」完全一致（T1 输出不变）；乱序输入（并行调用）
// 才能拿到客户端期望的顺序。
func (m *StreamMapper) geminiToolOrder() []int {
	order := make([]int, len(m.gemTools))
	for i := range order {
		order[i] = i
	}
	if len(order) > 1 {
		// `slices.SortStableFunc` 而非 `sort.SliceStable`：后者每次调用都要反射
		// 构造 swapper（1~2 alloc/终止帧），前者是泛型比较器（零反射）。稳定语义
		// 一致（含 NaN 无关的整数键），输出字节不变（A1 golden 钉住）。
		slices.SortStableFunc(order, func(a, b int) int {
			return cmp.Compare(m.gemTools[a].key, m.gemTools[b].key)
		})
	}
	return order
}

// geminiChatFinish 终止帧（裸 JSON 对象）：累积的工具调用一次性下发 +
// finishReason + 终态 usageMetadata。`[DONE]` 与正常 EOF（sserelay.Config.Terminal）
// 共用本出口，靠 m.done 保证恰好一次。
func (m *StreamMapper) geminiChatFinish() []byte {
	if m.done {
		return nil
	}
	m.done = true
	order := m.geminiToolOrder()
	parts := make([]any, 0, len(order))
	for _, i := range order {
		args := map[string]any{}
		if m.gemTools[i].args != "" {
			if err := json.Unmarshal([]byte(m.gemTools[i].args), &args); err != nil {
				noteRespDrop(m.dir, "tool_arguments_nonjson")
				args = map[string]any{}
			}
		}
		parts = append(parts, map[string]any{
			"functionCall": map[string]any{"name": m.gemTools[i].name, "args": args},
		})
	}
	cand := map[string]any{"index": 0}
	if len(parts) > 0 {
		// 无工具调用时**不写** `content`（空 `parts:[]` 不可渲染，P6 评审 #4）；
		// 只有文本/思考的流在终止帧里没有新内容，`finishReason` 就够。
		cand["content"] = map[string]any{"parts": parts, "role": "model"}
	}
	// finishReason：**resp 源与 mess 源**的终态事件已带 gemini 词汇
	// （STOP / MAX_TOKENS / ...），直接用它；chat 源才是 chat 词表
	// （stop/length/...）→ geminiFinishReason。三个来源里只有 chat 需要换算。
	// `gemFinish` 已有值就不能再走 chat 词表：把 `MAX_TOKENS` 喂给
	// geminiFinishReason 会掉进 OTHER（它认的是 length）。
	fr := m.gemFinish
	if fr == "" {
		fr = geminiFinishReason(m.stopReason)
	}
	// 干净 EOF / `[DONE]` 而 chat 上游**没给** finish_reason（截断、只发 data 帧、
	// 或客户端就在 `[DONE]` 处结束）：`geminiFinishReason("")` 回空串 = 省略字段，
	// 终端帧就缺 `finishReason` 了。gemini Chat API 的终态候选恒有它（缺省 `OTHER`
	// ——「上游没给原因」不是「正常结束」，冒充 STOP 更坏），与同包另两方向同口径
	// （`gemini_to_resp` 的 `geminiFinishFromIncomplete("")`、`gemini_to_mess` 的
	// `messStopToGeminiDefault`）。判据必须落在**换算后**的 `fr` 上：写成
	// `if m.gemFinish == ""` 会把合法的 STOP/MAX_TOKENS 覆盖成 OTHER。
	if fr == "" {
		fr = geminiFinishFromIncomplete("")
	}
	if fr != "" {
		cand["finishReason"] = fr
	}
	out := map[string]any{"candidates": []any{cand}}
	if m.it+m.ot > 0 {
		out["usageMetadata"] = geminiUsageMetadata(m.it, m.ot, m.cached)
	}
	if m.model != "" {
		out["modelVersion"] = m.model
	}
	frame, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return frame
}
