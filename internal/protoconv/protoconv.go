// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package protoconv 提供网关级协议转换（只补差语义）：客户端协议请求体
// → 模板协议请求体（ConvertRequest）、模板协议响应 → 客户端协议响应
// （ConvertResponse 非流式 JSON / StreamMapper 流式 SSE 事件映射）。
//
// 边界（用户拍板）：转换器是网关能力，标准库实现（encoding/json），与
// OpenAI/Anthropic SDK 零耦合（缺名帧事件名推断与 sserelay 共用
// InferEventName——热路径零分配锚定 + 回退全量解码）；四方向分派按
// groups.protocol_convert 快照值（off 不经过本包——热路径分支在
// internal/proxy 判定）；WS 帧流转换不做（resp-ws 1:1 透传 范围）。
package protoconv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// ErrUnsupportedDirection 方向尚未接线（能力表三项未全真）的唯一 sentinel。
// 调用方必须用 errors.Is 判定，**禁止字符串匹配**——service 的配置校验、
// proxy 的流式 fail-closed 守卫与门禁 (c3) 都靠它区分"未支持方向"与
// "输入非法"这类普通错误。
var ErrUnsupportedDirection = errors.New("protoconv: unsupported direction")

// DirectionCaps 单方向的能力三元组：三项全真才算 GA（可对外宣称支持）。
// 新增方向上线时逐里程碑打开（请求面 → 响应面 → 流式），避免"能配置但
// 跑不了"的半成品窗口：service 用它拒绝未 GA 方向、proxy 用它做流式
// fail-closed 400（在写 SSE 头之前）。
type DirectionCaps struct {
	Request  bool // ConvertRequest 已实现
	Response bool // ConvertResponse 已实现（非流式）
	Stream   bool // StreamMapper.Map / Finish 已实现（流式）
}

// dirCaps 方向能力表（按 **domain 值** 索引；生产侧不存在也不需要
// domain→direction 映射）。未登记条目 → 零值（三项 false）→ fail-closed。
var dirCaps = map[domain.ProtocolConvert]DirectionCaps{
	// 既有 4 方向：早已 GA，三项恒 true。
	domain.ProtocolConvertChatToResp: {Request: true, Response: true, Stream: true},
	domain.ProtocolConvertMessToResp: {Request: true, Response: true, Stream: true},
	domain.ProtocolConvertRespToMess: {Request: true, Response: true, Stream: true},
	domain.ProtocolConvertChatToMess: {Request: true, Response: true, Stream: true},
	// 新增 2 方向（mess/resp 客户端 → chat 上游）：逐里程碑打开（请求面 → 响应面
	// → 流式）。未 GA（三项未全真）时配置层直接 400，流式入口 fail-closed ——
	// 宁可不支持，也不给客户端 200 + 空流（比 400 难排查得多）。
	// 两个方向的请求面 / 非流式响应面 / 流式全部接线（M2 + M3）⇒ GA。
	domain.ProtocolConvertMessToChat: {Request: true, Response: true, Stream: true},
	domain.ProtocolConvertRespToChat: {Request: true, Response: true, Stream: true},
	// gemini 客户端 → chat 上游（spec gemini-client-chat T1）：请求面/非流式
	// 响应面/流式全部接线 ⇒ 三项全开。T2/T3 的其余五个方向尚未登记
	// （未登记 = 零值三项 false = fail-closed，见 matrix D8 分期裁决）。
	domain.ProtocolConvertGeminiToChat: {Request: true, Response: true, Stream: true},
	// gemini 客户端 → Responses 上游（spec gemini-to-resp T2a）：与 T1 共用
	// **同一份**请求映射遍历（gemini_in.go 的 walkGeminiRequest）+ 本方向自己的
	// 发射器。三项全开（请求面 / 非流式响应面 / 流式）。
	domain.ProtocolConvertGeminiToResp: {Request: true, Response: true, Stream: true},
	// gemini 客户端 → Messages 上游（spec gemini-to-mess T2b）：与 T1/T2a 共用
	// **同一份**请求映射遍历 + 同一份停因/usage/schema 单点，本方向只多一个发射器
	// + 一个响应投影 + 一个流 mapper。三项全开。
	domain.ProtocolConvertGeminiToMess: {Request: true, Response: true, Stream: true},
	// chat 客户端 → gemini 原生上游（spec chat-to-gemini，全仓第 10 个方向；gemini
	// 首次作为**上游**出现）。请求面/非流式响应面/流式全部接线 ⇒ 三项全开。
	domain.ProtocolConvertChatToGemini: {Request: true, Response: true, Stream: true},
	// resp 客户端 → gemini 原生上游（spec resp-mess-to-gemini T3-1）：与
	// chat_to_gemini **共用**请求发射器（gemini_req.go）+ 响应源适配器
	// （gemini_source.go），本方向只多一个读侧适配器 + 两个客户端叶子。三项全开。
	domain.ProtocolConvertRespToGemini: {Request: true, Response: true, Stream: true},
	// mess 客户端 → gemini 原生上游（spec resp-mess-to-gemini T3-2，全仓第 12 个
	// 方向）：同上，第三个源。三项全开。
	domain.ProtocolConvertMessToGemini: {Request: true, Response: true, Stream: true},
}

// Capability 方向能力查询（未登记 → 零值，即三项 false）。
func Capability(dir domain.ProtocolConvert) DirectionCaps { return dirCaps[dir] }

// StreamSupported 流式是否支持（proxy 流式入口的 fail-closed 守卫用它）。
func StreamSupported(dir domain.ProtocolConvert) bool { return dirCaps[dir].Stream }

// ConvertRequest 把客户端协议请求体转换为 dir 指向的模板协议请求体（返回的
// 字节即模板协议上游请求体，可直接转发）。转换器按目标协议规范映射字段；
// 目标协议无对应参数的字段（如 chat 的 frequency_penalty → resp 无此参数）
// 按规范丢弃。model 恒保持（调度器 ModelMapping 在转换后改写）。
func ConvertRequest(body []byte, dir domain.ProtocolConvert) ([]byte, error) {
	switch dir {
	case domain.ProtocolConvertChatToResp:
		return chatToRespRequest(body)
	case domain.ProtocolConvertMessToResp:
		return messToRespRequest(body)
	case domain.ProtocolConvertRespToMess:
		return respToMessRequest(body)
	case domain.ProtocolConvertChatToMess:
		return chatToMessRequest(body)
	case domain.ProtocolConvertMessToChat:
		return messToChatRequest(body)
	case domain.ProtocolConvertRespToChat:
		return respToChatRequest(body)
	case domain.ProtocolConvertGeminiToChat:
		return geminiToChatRequest(body)
	case domain.ProtocolConvertGeminiToResp:
		return geminiToRespRequest(body)
	case domain.ProtocolConvertGeminiToMess:
		return geminiToMessRequest(body)
	case domain.ProtocolConvertChatToGemini:
		return chatToGeminiRequest(body)
	case domain.ProtocolConvertRespToGemini:
		return respToGeminiRequest(body)
	case domain.ProtocolConvertMessToGemini:
		return messToGeminiRequest(body)
	}
	return nil, fmt.Errorf("%w: %q", ErrUnsupportedDirection, dir)
}

// ConvertResponse 把模板协议的非流式响应 JSON 转换为客户端协议响应 JSON。
func ConvertResponse(body []byte, dir domain.ProtocolConvert) ([]byte, error) {
	switch dir {
	case domain.ProtocolConvertChatToResp:
		return respToChatResponse(body)
	case domain.ProtocolConvertMessToResp:
		return respToMessResponse(body)
	case domain.ProtocolConvertRespToMess:
		return messToRespResponse(body)
	case domain.ProtocolConvertChatToMess:
		return messToChatResponse(body)
	case domain.ProtocolConvertMessToChat:
		return chatToMessResponse(body)
	case domain.ProtocolConvertRespToChat:
		return chatToRespResponse(body)
	case domain.ProtocolConvertGeminiToChat:
		return chatToGeminiResponse(body)
	case domain.ProtocolConvertGeminiToResp:
		return respToGeminiResponse(body)
	case domain.ProtocolConvertGeminiToMess:
		return messToGeminiResponse(body)
	case domain.ProtocolConvertChatToGemini:
		return geminiToChatResponse(body)
	case domain.ProtocolConvertRespToGemini:
		return geminiToRespResponse(body)
	case domain.ProtocolConvertMessToGemini:
		return geminiToMessResponse(body)
	}
	return nil, fmt.Errorf("%w: %q", ErrUnsupportedDirection, dir)
}

// NewStreamMapper 构造有状态的流式响应事件映射器（每 SSE 流一个实例；
// 跨事件状态：id/model、用量累积、mess→resp 的块级输出累积）。块级累积
// map（blockStarted 等）懒初始化（ensureBlocks）——chat→resp 等
// 方向从不使用，免每流 6 个 map 分配。
func NewStreamMapper(dir domain.ProtocolConvert) *StreamMapper {
	return &StreamMapper{dir: dir}
}

// ensureBlocks 懒初始化 mess→resp / resp→mess 方向的内容块累积状态
// （首个块级事件到达时分配）。
func (m *StreamMapper) ensureBlocks() {
	if m.blockStarted == nil {
		m.blockStarted = make(map[int64]bool)
		m.blockStopped = make(map[int64]bool)
		m.textByIndex = make(map[int64]string)
		m.argsByIndex = make(map[int64]string)
		m.fcNames = make(map[int64]string)
		m.fcIDs = make(map[int64]string)
		m.thinkBlocks = make(map[int64]*thinkingBlock)
		m.ensureIndexes()
	}
}

// ensureIndexes 懒初始化 content index 分配表与跨事件身份表（resp→mess 方向；
// 只有用得上 index 映射的路径才付这份分配）。
func (m *StreamMapper) ensureIndexes() {
	if m.allocIndex == nil {
		m.allocIndex = make(map[allocKey]int64)
		m.owner = make(map[int64]allocKey)
		m.itemIndex = make(map[blockKey]int64)
	}
}

// 流式中内容块的 kind（content index 分配键的一半，spec §4.5 第 1 条）。
const (
	kindText     = "text"
	kindToolUse  = "tool_use"
	kindThinking = "thinking"
)

// allocKey content index 的分配键 = (output_index, kind)：同一 output_index 上
// 不同 kind 必须拿到不同 content index（spec §4.5 第 1 条）。
type allocKey struct {
	oi   int64
	kind string
}

// blockKey 内容块的跨事件身份键：(item id 或 output_index) + **kind**（spec
// §4.5 第 2 条：delta 用 item_id、done 用 item.id；kind 见第 1 条）。
//
// kind 必须进键：id 只在同一 kind 内唯一，非规范中转会让 reasoning item 与
// message / function_call 共用同一个 id，键不含 kind 就会把一个块的事件解到
// 另一个块的 index 上（正文被塞进 thinking 块、或 thinking 的 done 关掉正文块）。
type blockKey struct {
	id   string
	oi   int64
	kind string
}

// blockKeyOf 事件 → 跨事件身份键（id 优先，缺失时退化为 output_index；两者都带
// kind，任何情况下都不裸用 output_index 作身份）。
func blockKeyOf(id string, oi int64, kind string) blockKey {
	if id != "" {
		return blockKey{id: id, kind: kind}
	}
	return blockKey{oi: oi, kind: kind}
}

// contentIndex 把 resp output_index 分配成 anthropic content index：基值取
// output_index 本身，已被其他 (output_index, kind) 占用则取 nextIndex（保持
// TestAPIAlignRespMessStreamIndex 语义）。
func (m *StreamMapper) contentIndex(oi int64, kind string) int64 {
	m.ensureIndexes()
	key := allocKey{oi: oi, kind: kind}
	if idx, ok := m.allocIndex[key]; ok {
		return idx
	}
	idx := oi
	if holder, taken := m.owner[idx]; taken && holder != key {
		idx = m.nextIndex
	}
	for {
		if holder, taken := m.owner[idx]; !taken || holder == key {
			break
		}
		idx++
	}
	m.allocIndex[key] = idx
	m.owner[idx] = key
	if idx >= m.nextIndex {
		m.nextIndex = idx + 1
	}
	return idx
}

// blockIndex 跨事件身份键 → content index：已知则复用（同一块的所有事件落同一
// index），未知则按 (output_index, kind) 新分配并登记。
func (m *StreamMapper) blockIndex(key blockKey, oi int64, kind string) int64 {
	if idx, ok := m.itemIndex[key]; ok {
		return idx
	}
	idx := m.contentIndex(oi, kind)
	m.itemIndex[key] = idx
	return idx
}

// ownBlockIndex 与 blockIndex 相同，但要求命中的 index **确实属于本 kind**：被
// 其他 kind 占用（典型：该 index 已是 thinking 块）时按 (output_index, kind)
// 重新分配并覆写映射——撞车的 id 不得让正文 delta 落进 thinking 块。被顶掉的
// 那个块保持自己的 index 不动（它的 thinkBlocks / 状态都没被改写）。
func (m *StreamMapper) ownBlockIndex(key blockKey, oi int64, kind string) int64 {
	if idx, ok := m.itemIndex[key]; ok && m.indexOwnedBy(idx, kind) {
		return idx
	}
	idx := m.contentIndex(oi, kind)
	m.itemIndex[key] = idx
	return idx
}

// indexOwnedBy content index 是否由该 kind 持有（且不是 thinking 块占用的）。
func (m *StreamMapper) indexOwnedBy(index int64, kind string) bool {
	if m.thinkBlocks[index] != nil {
		return kind == kindThinking
	}
	holder, taken := m.owner[index]
	return taken && holder.kind == kind
}

// --- Responses / Anthropic usage 口径（唯一真相；改动前必读）---
//
// 网关内部 Responses（resp）侧 usage.input_tokens 恒为**总量（gross）**：
//
//	input_tokens = uncached_input + cache_read + cache_write
//
// input_tokens_details.cached_tokens（= cache_read）与
// input_tokens_details.cache_write_tokens（= cache_write）都是 input_tokens 的
// **子集**（cached ⊆ input、cache_write ⊆ input）。该包含关系由 codex 源码
// 证实：codex-rs/protocol/src/protocol.rs:2426-2432 令
// non_cached_input() = (input_tokens - cached_input_tokens).max(0)（cached ⊆
// input）；codex-rs/codex-api/src/sse/responses.rs:128-143 把
// input_tokens_details.cached_tokens / cache_write_tokens 作为 input_tokens 的
// 明细子字段（其测试用例 input_tokens=100 配 cached=40 / cache_write=60）。
//
// Anthropic Messages（mess）侧相反：input_tokens 是**净额（net，不含缓存）**，
// cache_read_input_tokens / cache_creation_input_tokens 是独立字段。故 resp↔mess
// 必须换算（此前 resp→mess 不减、mess→resp 相加，往返把 input_tokens 从 10
// 膨胀到 17——P0-1）：
//
//	resp→mess：net = input_tokens - cache_read - cache_write（下限 0）
//	mess→resp：gross = input_tokens + cache_read + cache_write
//
// 计费侧同此口径（internal/proxy/usage_extract.go、internal/billing/cost.go）：
// 按 net（uncached）计 input 单价，cache_read / cache_write 各自单价——消除
// cache_write 被 input 价与 cache-write 价双重计费（P0-2）。

// respInputGross 由 Anthropic 侧净额 + 缓存分量重建 resp（gross）input_tokens。
func respInputGross(net, cacheRead, cacheWrite int64) int64 {
	return net + cacheRead + cacheWrite
}

// respInputNet 由 resp（gross）input_tokens 反推 Anthropic 侧净额（下限 0——
// 病态上游 input_tokens < cache_read + cache_write 时钳 0 防负值；口径见上）。
func respInputNet(gross, cacheRead, cacheWrite int64) int64 {
	net := gross - cacheRead - cacheWrite
	if net < 0 {
		return 0
	}
	return net
}

// messInputTotal Messages 净额 + cache_creation + cache_read → resp（gross）
// input_tokens（口径见本文件上方「Responses / Anthropic usage 口径」）。
func (m *StreamMapper) messInputTotal() int64 {
	return respInputGross(m.it, m.cached, m.cacheCreate)
}

// setMessUsage 全量记录 Messages usage（message_start 首帧）：三项都写入
// （缺失为 0）。
func (m *StreamMapper) setMessUsage(u map[string]any) {
	m.it = intOr0(u, "input_tokens")
	m.cached = intOr0(u, "cache_read_input_tokens")
	m.cacheCreate = intOr0(u, "cache_creation_input_tokens")
}

// mergeMessUsage 合并记录 Messages usage（message_delta 覆盖 message_start）：
// 只覆盖出现的累计字段。
func (m *StreamMapper) mergeMessUsage(u map[string]any) {
	if _, ok := u["input_tokens"]; ok {
		m.it = intOr0(u, "input_tokens")
	}
	if _, ok := u["cache_read_input_tokens"]; ok {
		m.cached = intOr0(u, "cache_read_input_tokens")
	}
	if _, ok := u["cache_creation_input_tokens"]; ok {
		m.cacheCreate = intOr0(u, "cache_creation_input_tokens")
	}
}

// StreamMapper 按方向把模板协议的 SSE 事件映射为客户端协议帧（[]byte 即完整
// 帧字节，含 event/data 行与结尾空行）。映射帧复用 mapper 内缓冲（buf/dbuf），
// 生命周期仅限本次 Map 调用——调用方（sserelay Mapper 契约）立即写出后丢弃，
// 下一帧复用同一缓冲，逐帧零分配。chat→resp 方向为字节级组装，其余方向仍
// 为 map 组装（EncodeFrame）。
type StreamMapper struct {
	dir domain.ProtocolConvert

	started     bool // 已发出首事件（防御重复的 created/start）
	done        bool // 已产终态或结束映射（防御重复收尾；不代表上游成功）
	messStopped bool // 源消息已结束；Chat 没有收到 delta 时并未交付终态（done 仍为假）
	id          string
	model       string
	created     int64
	it, ot      int64 // 用量（input/output tokens；mess 侧 it 是未含缓存的 input_tokens）
	cached      int64 // cache_read / cached_tokens
	cacheCreate int64 // mess cache_creation_input_tokens（不计入 cached_tokens）
	// createdSet chat 源流式：源帧是否携带过 created —— 存在才映射成
	// created_at，缺省则**省略该字段**（转换器不发明时间戳，spec §5.5）。
	createdSet bool
	// reasoningTokens chat 源流式：completion_tokens_details.reasoning_tokens 的
	// 最新值（覆盖语义，末帧为准）。resp 目标写进 output_tokens_details；
	// mess 目标无承载位（终态由 messUsageOf 计一次丢弃）。
	reasoningTokens int64
	reason          string
	// stopReason chat 源的原始 finish_reason（stop/length/tool_calls/...）：
	// 收到就记、**不在此处翻译**（mess 走 messStopFromChat，resp 走 chatRespStatus）。
	stopReason string

	// chat 源（MessToChat / RespToChat）流式的块索引：text/thinking 各一个，
	// 工具调用按 chat 的 tool_calls[i].index 映射。
	thinkIdx int64
	textIdx  int64
	// tools chat 工具调用块（列表顺序 = chatAlloc 分配序 = 首片到达序）；
	// toolIdx 把 chat 的 tool_calls[i].index 映射到 tools 下标（同一块可能被
	// 多个 index 指着）。
	tools   []*chatToolBlock
	toolIdx map[int64]int

	// resp→mess：content index 分配（键 = (output_index, kind)）与跨事件身份
	// （item id → content index；spec §4.5）。
	allocIndex map[allocKey]int64
	owner      map[int64]allocKey
	itemIndex  map[blockKey]int64
	nextIndex  int64
	// nonThinkSeen 该响应已出现非 thinking 块 → thinking 门关闭（spec §4.5
	// 第 4 条：thinking / redacted_thinking 只允许出现在首个非 thinking 块之前）。
	nonThinkSeen bool

	// 字节级帧组装复用缓冲（chat→resp 流式路径）：buf = 输出帧；dbuf =
	// delta/usage 预组装；ubuf = completed 帧上从 dbuf 拷出的 usage，
	// 避免 chatChunkFrame 覆盖 dbuf 前再分配一次。帧返回后下一帧覆盖，
	// 调用方不得跨帧保留。
	buf  []byte
	dbuf []byte
	ubuf []byte

	// mess→resp（RespToMess）方向：块级累积状态。
	blockStarted map[int64]bool
	blockStopped map[int64]bool
	textByIndex  map[int64]string
	argsByIndex  map[int64]string
	fcNames      map[int64]string
	fcIDs        map[int64]string
	blockOrder   []int64 // 内容块出现顺序（output items 保持顺序）
	// mess 目标（MessToGemini）的块切换状态：Anthropic 的块必须顺序闭合
	// （下一块 start 之前先 stop 上一块），而 gemini 的 parts 可以任意交错。
	messBlockOpen bool
	messBlockIdx  int64
	messBlockKind string

	// thinking 块级状态（content index 键；存在 = 该 index 是 thinking /
	// redacted_thinking 块）。text 与 signature_delta 累积、redacted 的 data 原样
	// 保存——mess→resp 在 message_stop 用它产出 reasoning item 与信封；
	// resp→mess 用它判定 index 是否为 thinking 块并承接信封签名。
	thinkBlocks map[int64]*thinkingBlock

	// gemini 目标（GeminiToChat / GeminiToResp）流式专属状态：工具调用只能在终止
	// 帧一次性给出（Gemini 的 functionCall 是完整对象、无 index）——见
	// geminiToolCall 的说明。懒初始化（其余方向零成本）。
	gemTools   []geminiToolCall
	gemToolIdx map[int64]int
	// blocked 上游以 `promptFeedback.blockReason` 拦下这轮（0 候选）：终态必须是
	// incomplete/content_filter（resp）/ refusal（mess），不是 completed。
	blocked bool
	// gemFinish resp 源 / Mess 源的终态 finishReason（已是 gemini 词汇：STOP /
	// MAX_TOKENS / SAFETY / OTHER）。非空时终止帧直接用它，**不再**过
	// geminiFinishReason 的 chat 词表（`MAX_TOKENS` 在那儿会掉进 OTHER）。
	gemFinish string
	// gem 目标 + Mess 上游（GeminiToMess）流式专属状态（懒增长，其余方向零成本）：
	//   - gemThoughtIdx：content_block_start 声明为 thinking 的 content index
	//     （"thought 位"）。非规范上游把思考正文发成 text_delta 时靠它标
	//     thought:true；
	//   - gemRedacted：声明为 redacted_thinking 的 content index，stop 时计数一次
	//     后移除（重复 stop 不重复计数）。
	gemThoughtIdx []int64
	gemRedacted   []int64

	// gemini 作为**上游**（ChatToGemini）的流式状态：出现过的候选 index（终态按
	// 出现序逐个收尾 choices[]）与函数调用槽位（id/index 全流稳定）。
	// 其余方向零成本（切片 nil、槽位零值）。
	gemCand     []int64
	gemToolSlot geminiSourceToolSlot

	// Gemini 上游按四个原始累计值独立合并，仅在输出时合成总输出。
	gemUsage GeminiUsage
	// gemRespItems 已发过 `response.output_item.added` 的 resp 输出项（出现序）。
	// Finish() 只回放这张表补 `response.output_item.done` —— 上游不发终态就 EOF
	// 时客户端否则永远等不到项收尾（spec §4.6.1）。
	gemRespItems []*gemRespStreamItem
}

// Map 把一个模板协议 SSE 事件映射为客户端协议帧；drop=true 丢弃该帧。
// 缺 event: 名（data-only）帧不丢：data 为 JSON 对象且含字符串 type
// 字段时按该值推断事件名（resp/messages 帧 type 与事件名同值约定，非规范
// 上游如仓库 fakeupstream /v1/responses 缺 event: 行），推断出 → 与具名帧
// 同分派；无法推断（非 JSON / 无 type 字段）→ 原样透传 data 帧保留字节。
// 空帧（无字节可透传）→ 丢弃。chat 的 [DONE] 等终止帧由映射器自行产出，
// 透传仅兜底非规范上游。
func (m *StreamMapper) Map(name string, data []byte) ([]byte, bool) {
	return m.MapWithResponseErrorText(name, data, nil)
}

// MapWithResponseErrorText 仅在合成 response.failed 时借用 project 处理上游
// 字符串，不保留回调，也不改动输出项、ID、用量或其它协议的错误。
func (m *StreamMapper) MapWithResponseErrorText(name string, data []byte, project func(string) string) ([]byte, bool) {
	// resp / mess 客户端 + gemini 上游（T3-1 / T3-2）：gemini 帧是「每帧一个完整
	// GenerateContentResponse」、无 `event:`、无顶层 `type`、无 `[DONE]`，落到下面的
	// 缺名推断必然失败并**整帧透传** ⇒ 必须在这里前置具名分派。**两 case 必须插在
	// 下面 `Target()==Gemini` 早返回之前**（那个早返回属于 chat 叶子，见 §2.4）；
	// 也不得把早返回收窄成 `m.dir == ChatToGemini`（同样会让裸帧透传、Finish 的
	// case 永不可达）。
	switch m.dir {
	case domain.ProtocolConvertRespToGemini:
		return m.mapGeminiSourceFrameResp(data, project)
	case domain.ProtocolConvertMessToGemini:
		return m.mapGeminiSourceFrameMess(data)
	}
	// 注意顺序：下面 `Target() == FormatGemini` 的早返回**属于 chat 叶子**
	// （`chat_to_gemini`）；新增两方向必须在它之前具名分派，且**不得**把那个早返回
	// 收窄成 `m.dir == ChatToGemini`（gemini 帧无 event: 行、无顶层 type ⇒ 缺名推断
	// 失败 ⇒ 裸帧透传，`Finish` 的新 case 永不可达）。
	// gemini 作为**上游**（chat 客户端 → gemini 原生，spec chat-to-gemini §4.6）：
	// 帧是每帧一个完整 GenerateContentResponse（无 event: 行、无 type 字段、无
	// `[DONE]`），任何缺名帧推断都会失败。判据用既有 `Target()`（不新增谓词），
	// 必须在下面的推断之前分派——顺序反了就会把整帧原样透传给 chat 客户端。
	target := m.dir.Target()
	if target == domain.FormatGemini {
		return m.mapGeminiSourceFrame(data)
	}
	// chat 上游的帧既没有 event: 行也没有顶层 type，靠下面的推断必然失败并原样
	// 透传（客户端会收到一堆非本协议的字节）。故 chat 源两方向直接自解析。
	if m.dir == domain.ProtocolConvertMessToChat || m.dir == domain.ProtocolConvertRespToChat {
		return m.mapChatChunk(data, project)
	}
	// gemini 客户端目标（上游同样是 chat）**单独**分派：gemini 的帧契约
	// （每帧完整 GenerateContentResponse、无 event: 行、无 [DONE]）与 mess/resp
	// 目标都不同，不能并进上面两个 chat 目标分支（那会让既有两方向每处
	// `if resp 否则 mess` 二分支都要长第三条腿）。
	if m.dir == domain.ProtocolConvertGeminiToChat {
		return m.mapChatChunkToGemini(data)
	}
	// resp 源的 gemini 目标（T2a）：事件是 resp 的 SSE（带 event: 名与顶层
	// type），与 chat 源的"无事件名/无 type"完全相反，故也单独分派。
	if m.dir == domain.ProtocolConvertGeminiToResp {
		return m.mapRespToGemini(name, data)
	}
	if name == "" {
		name = string(sserelay.InferEventName(data))
	}
	if target == domain.FormatAnthropic {
		return m.MapMessages(name, data, nil, project)
	}
	if name == "" {
		if len(data) == 0 {
			return nil, true
		}
		return encodeDataFrame(data), false
	}
	switch m.dir {
	case domain.ProtocolConvertChatToResp:
		return m.mapRespToChat(name, data)
	case domain.ProtocolConvertMessToResp:
		return m.mapRespToMess(name, data)
	}
	return nil, true
}

func responseFailureCode(code string, project func(string) string) string {
	if code == "" {
		return "upstream_error"
	}
	if project != nil {
		return project(code)
	}
	return code
}

func responseFailureFields(e map[string]any, codeKey string, project func(string) string) map[string]any {
	code, _ := str(e, codeKey)
	msg, _ := str(e, "message")
	if project != nil {
		msg = project(msg)
	}
	return map[string]any{"code": responseFailureCode(code, project), "message": msg}
}

// MapMessages 接收已归一事件名。仅对可识别的源终态，在构造回执前同步调用 seal；
// project 与 MapWithResponseErrorText 同义。不保留回调或帧。独立使用 Map 时
// seal 为 nil，沿用逐帧累积的用量。
func (m *StreamMapper) MapMessages(name string, data []byte, seal func(), project func(string) string) ([]byte, bool) {
	if m.done || m.messStopped {
		if m.dir == domain.ProtocolConvertGeminiToMess {
			noteRespDrop(m.dir, "frame_after_terminal")
		}
		return nil, true
	}
	if name == "" {
		// Gemini 不能把 SSE 片段塞进 JSON 数组；Chat 的 [DONE] 只由收尾构造。
		if len(data) == 0 || m.dir == domain.ProtocolConvertGeminiToMess ||
			(m.dir == domain.ProtocolConvertChatToMess && bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]"))) {
			return nil, true
		}
		return encodeDataFrame(data), false
	}
	ev, err := decodeObj(data)
	if err != nil {
		return nil, true
	}
	if name == "message_stop" || name == "error" {
		e, ok := ev["error"].(map[string]any)
		// Chat / Responses 只认带错误对象的事件；Gemini 认事件名，不发明信封。
		if name == "error" && !ok && m.dir != domain.ProtocolConvertGeminiToMess {
			return nil, true
		}
		if seal != nil {
			seal()
		}
		if name == "message_stop" {
			m.messStopped = true
			frame := m.Finish()
			return frame, len(frame) == 0
		}
		m.done = true
		switch m.dir {
		case domain.ProtocolConvertRespToMess:
			return m.messRespError(e, project), false
		case domain.ProtocolConvertChatToMess:
			msg, _ := str(e, "message")
			return EncodeFrame("", map[string]any{"error": map[string]any{"message": msg}}), false
		case domain.ProtocolConvertGeminiToMess:
			noteRespDrop(m.dir, "stream_error_chunk")
		}
		return nil, true
	}
	switch m.dir {
	case domain.ProtocolConvertRespToMess:
		return m.mapMessToResp(name, ev)
	case domain.ProtocolConvertChatToMess:
		return m.mapMessToChat(name, ev)
	case domain.ProtocolConvertGeminiToMess:
		return m.mapMessToGemini(name, ev)
	}
	return nil, true
}

// ApplyMessagesUsage 用同一份结算分量生成回执。仅 Gemini 在 mapper 内就存 gross。
func (m *StreamMapper) ApplyMessagesUsage(net, output, read, write int64) {
	m.it, m.ot, m.cached, m.cacheCreate = net, output, read, write
	if m.dir == domain.ProtocolConvertGeminiToMess {
		m.it = m.messInputTotal()
	}
}

// itemID 合成 resp output item id（message item 专用；确定性，无需随机源）。
func (m *StreamMapper) itemID(index int64) string {
	return "msg_" + m.id + "_" + fmt.Sprint(index)
}

// thinkID 合成 resp reasoning item id（thinking 块专用；确定性、与 content
// index 一一对应，流式输出项与 delta 事件的 item_id 同源）。
func (m *StreamMapper) thinkID(index int64) string {
	return "rs_" + m.id + "_" + fmt.Sprint(index)
}

// CloseOpenBlocks closes outstanding Messages blocks before an out-of-band
// error, without manufacturing the successful terminal produced by Finish.
func (m *StreamMapper) CloseOpenBlocks() []byte { return m.closeOpenBlocks() }

// closeOpenBlocks 关闭仍打开的内容块（resp→mess 兜底：上游可能不发
// output_item.done / output_text.done / function_call_arguments.done，或流被截断
// 时由 Finish 收尾）。**按 index 升序遍历全部已 start 且未 stop 的块**
// （text / tool_use / thinking 一视同仁）——只兜 thinking 会让正文与工具块永不
// 收尾。thinking 块只补 stop，不补 signature_delta（签名只在上游 done 里可信）。
func (m *StreamMapper) closeOpenBlocks() []byte {
	var idx []int64
	for i, started := range m.blockStarted {
		if started && !m.blockStopped[i] {
			idx = append(idx, i)
		}
	}
	if len(idx) == 0 {
		return nil
	}
	slices.Sort(idx)
	var f []byte
	for _, i := range idx {
		m.blockStopped[i] = true
		f = append(f, EncodeFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})...)
	}
	return f
}

// BindableID 显式返回当前 mapper 已产出的**客户端可续接响应 id**（即映射帧
// 中作为 response.id 内嵌的那个 id；resp→mess 方向取自上游 message.id），在首个
// 携带 id 的事件（message_start）之前为空串。续接绑定的调用方在写出接缝处
// 读取本方法，而非反向解析映射帧字节——映射帧的 response_id/嵌套结构不构成
// 可绑定 id 的权威（连续绑定键必须与真实响应对象 id 同源）。
func (m *StreamMapper) BindableID() string { return m.id }

// Done 报告映射是否已收尾。判断后续读错是否在终态之后，应在 AbortOnce 前读取。
func (m *StreamMapper) Done() bool { return m.done }

// Finish 按方向返回**与目标 mapper 自产终止相同**的终止帧（流末补发用）：
//   - MessToResp（client=Messages）→ mirror mapRespToMess 的 response.completed
//     收尾：message_delta{stop_reason:"", stop_sequence:nil, usage:respUsageToMess(nil)}
//     ++ message_stop；
//   - ChatToResp（client=Chat）→ mirror mapRespToChat 终止：`data: [DONE]\n\n`；
//   - Messages 源的 message_stop 与干净 EOF 共用下方构造器；Chat 仅在见过
//     message_delta 时才发 finish + usage + [DONE]。
//
// **Finish 不承担幂等**：部分分支自身不置 m.done（ChatToResp 无条件返回
// `data: [DONE]`、MessToResp 不查 done），连调两次就会重复产出收尾帧。补发终态
// 一律调 `FinishOnce`；与 `AbortOnce` 共用幂等门，`Done()` 只是谓词。
func (m *StreamMapper) Finish() []byte {
	switch m.dir {
	case domain.ProtocolConvertMessToResp:
		// 正常 EOF（上游截断 / 只发 [DONE] / 缺 response.completed）时这是唯一的
		// 收尾出口：与 mapRespToMess 的 response.completed 同口径，先把所有未闭合
		// 的块 stop 掉，再发 message_delta ++ message_stop。
		f := m.closeOpenBlocks()
		f = append(f, EncodeFrame("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "", "stop_sequence": nil},
			"usage": respUsageToMess(nil),
		})...)
		return append(f, EncodeFrame("message_stop", map[string]any{"type": "message_stop"})...)
	case domain.ProtocolConvertChatToResp:
		return []byte("data: [DONE]\n\n")
	case domain.ProtocolConvertChatToMess:
		return m.messChatTerminal()
	case domain.ProtocolConvertRespToMess:
		// message_stop 和干净 EOF 共用 response.completed（累计 output/usage）。
		return m.respTerminal()
	case domain.ProtocolConvertMessToChat, domain.ProtocolConvertRespToChat:
		// 正常 EOF（上游没发 [DONE] 就关流）时 client 侧的收尾：与 chatTerminal
		// 同一条出口，靠 m.done 保证无论 [DONE] 还是 EOF 都**恰好一次**。
		// 调用方是 sserelay.Config.Terminal（见 proxy 的 streaming 装配）。
		return m.chatTerminal()
	case domain.ProtocolConvertGeminiToChat:
		// 正常 EOF（上游没发 [DONE] 就关流）时 client 侧的终态出口：与
		// mapChatChunkToGemini 的 [DONE] 收尾同一条出口（geminiChatFinish 内部
		// 按 m.done 去重）。**只产裸 JSON 对象**——`data:` 行（SSE）或 `[`/`,`/`]`
		// （JSON 数组模式）由 proxy 的 gemini 写出分支决定（spec §5.4）。
		return m.geminiChatFinish()
	case domain.ProtocolConvertRespToGemini:
		// resp 客户端 + gemini 上游（T3-1）：干净 EOF（上游没发 finishReason 就
		// 关流）时补一次终态：逐项 response.output_item.done + response.completed
		// （geminiRespClientTerminal 靠 m.done 去重，与 finishReason 到达同一出口）。
		return m.geminiRespClientTerminal()
	case domain.ProtocolConvertMessToGemini:
		// mess 客户端 + gemini 上游（T3-2）：干净 EOF 时补未闭合块的
		// content_block_stop + message_delta + message_stop（同一出口、m.done 去重）。
		// 缺了它客户端只看到半截流（sserelay 仅在 cfg.Terminal != nil 时补，转换车道恒装）。
		return m.geminiMessClientTerminal()
	case domain.ProtocolConvertGeminiToResp:
		// resp 源：上游既没发 response.completed 也没发 response.incomplete 就
		// 关流（截断/只发部分事件）时，用累计 usage + 已知/缺省 finishReason 补
		// 一次终态。已收过终态（m.done）时 FinishOnce 直接返回 nil（幂等门在此），
		// 故这里不会重复；`response.failed` 也已置 m.done（不补假成功）。
		if m.gemFinish == "" {
			m.gemFinish = geminiFinishFromIncomplete("")
		}
		return m.geminiChatFinish()
	case domain.ProtocolConvertChatToGemini:
		// gemini 上游（chat 客户端）的正常 EOF 收尾：上游没给 finishReason 就关流
		// 时补三帧终态（finish → usage-only → `[DONE]`），`m.done` 去重。
		return m.geminiChatClientTerminal()
	case domain.ProtocolConvertGeminiToMess:
		// Mess 源：上游既没发 `message_stop`（截断/只发部分事件）也没发 `error`
		// 就关流（m.done 时 FinishOnce 不会再调 Finish）⇒ 用累计 usage + 已知/缺省
		// finishReason 补一次终态；缺 finishReason 落 OTHER（不冒充 STOP）。
		// `error` 已置 m.done，故不会补假成功终态。
		if m.gemFinish == "" {
			m.gemFinish = messStopToGeminiDefault
		}
		return m.geminiChatFinish()
	}
	return nil
}

// FinishOnce 在干净 EOF 时补发终态。调用方不要再按 Done() 跳过收尾：即使
// 返回 nil，Gemini 客户端的 JSON 数组模式仍要靠终止帧路径闭合 `]`。
func (m *StreamMapper) FinishOnce() []byte { return m.finishOnce(false) }

// AbortOnce 在失败时只关闭 Messages 客户端已打开的块，不补成功终态。
// 错误信封由调用方写出；本方法与 FinishOnce 任一收尾后，再调均返回 nil。
func (m *StreamMapper) AbortOnce() []byte { return m.finishOnce(true) }

func (m *StreamMapper) finishOnce(abort bool) []byte {
	if m.done {
		return nil
	}
	var out []byte
	if !abort {
		out = m.Finish()
	} else if m.dir.Client() == domain.FormatAnthropic {
		out = m.closeOpenBlocks()
	}
	// 多数收尾构造器自己检查 m.done，必须在 Finish() 后置位；空流也关闭。
	m.done = true
	return out
}

// RespSourceStatus RESP 源流事件（`response.*`）的终态分类。
type RespSourceStatus uint8

const (
	// RespSourceAlive 非终态事件（created / *_delta / output_item.* / in_progress…）。
	RespSourceAlive RespSourceStatus = iota
	// RespSourceCompleted `response.completed`：正常收尾。
	RespSourceCompleted
	// RespSourceIncomplete `response.incomplete`：**合法收尾**，只是被截断
	// （max_output_tokens / content_filter / max_messages…）。它与 completed 走
	// **同一条**收尾路径——停因由 `response.status` + `incomplete_details.reason`
	// 决定（`chatFinishFromIncomplete` / `respToMessStopReason` 已各自处理）。
	RespSourceIncomplete
	// RespSourceFailed `response.failed`：错误收尾（不是正常终态）。
	RespSourceFailed
)

// RespSourceTerminal RESP 源事件名 → 终态分类。**这是唯一判据**（spec
// backlog-behavior-fixes S2）：`mapRespToChat`（chat 客户端）与 `mapRespToMess`
// （mess 客户端）都只调它，两个文件里不再出现 `"response.completed"` 字面量。
//
// 为什么必须合一：两份字面量 switch 就是 `response.incomplete` 漏收尾的成因——
// 上游截断时（`max_output_tokens`，客户端侧完全合法的一轮）chat / mess 客户端
// 拿不到任何终止帧，只能等连接关闭；而 gemini 客户端侧早就在 `gemini_source.go`
// / `gemini_resp_stream.go` 里按「两个终态值」处理了。判据归一后新增终态值只改
// 这里一处。
//
// 输入是 **SSE 事件名**（`event:` 行；缺名帧由 `Map` 用
// `sserelay.InferEventName` 从 data.type 推断后同样走这里）。零分配、可内联。
func RespSourceTerminal(name string) RespSourceStatus {
	switch name {
	case "response.completed":
		return RespSourceCompleted
	case "response.incomplete":
		return RespSourceIncomplete
	case "response.failed":
		return RespSourceFailed
	}
	return RespSourceAlive
}

// EncodeFrame 组装 SSE 帧字节：name 非空 → "event: name\n" 行；data 为 JSON
// 载荷（marshal 为单行 data）。载荷不可 marshal（转换器仅产出 map/string 等
// 可序列化值）→ 返回 nil，调用方按丢弃处理。
func EncodeFrame(name string, data any) []byte {
	payload, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	out := make([]byte, 0, len(name)+len(payload)+16)
	if name != "" {
		out = append(out, "event: "...)
		out = append(out, name...)
		out = append(out, '\n')
	}
	out = append(out, "data: "...)
	out = append(out, payload...)
	out = append(out, '\n', '\n')
	return out
}

// encodeDataFrame 把 data 载荷编码为 data-only SSE 帧（缺名帧透传用）。
// 多行 payload 逐行重建 data: 前缀——SSE 规范连续 data: 行以 \n 连接，
// 单行内嵌换行会变成无冒号行被客户端忽略（语义丢失）。
func encodeDataFrame(data []byte) []byte {
	out := make([]byte, 0, len(data)+len(data)/2+8)
	for start := 0; start < len(data); {
		out = append(out, "data: "...)
		i := bytes.IndexByte(data[start:], '\n')
		if i < 0 {
			out = append(out, data[start:]...)
			break
		}
		out = append(out, data[start:start+i]...)
		out = append(out, '\n')
		start += i + 1
	}
	// 帧尾：末行换行 + 空行（帧终止）
	out = append(out, '\n', '\n')
	return out
}

// decodeObj 解析 JSON 对象（转换器输入恒为对象）。
func decodeObj(body []byte) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// str 读字符串字段。
func str(m map[string]any, key string) (string, bool) {
	if v, ok := m[key]; ok && v != nil {
		if s, ok := v.(string); ok {
			return s, true
		}
	}
	return "", false
}

// arr 读数组字段。
func arr(m map[string]any, key string) ([]any, bool) {
	if v, ok := m[key]; ok {
		if a, ok := v.([]any); ok {
			return a, true
		}
	}
	return nil, false
}

// num 读 JSON number 字段（float64 解码）。
func num(m map[string]any, key string) (float64, bool) {
	if v, ok := m[key]; ok && v != nil {
		if f, ok := v.(float64); ok {
			return f, true
		}
	}
	return 0, false
}

// intOr0 读整数字段（缺失/类型异常 → 0）。浮点越界（病态大数，超出 int64
// 范围如 1e400 或 ±Inf）→ 0：Go 的 float64→int64 转换在越界时是**实现相关**的
// 垃圾值（Go 规范未定义），与 scanIntValueOK/gjsonNumInt 的「保守 0」一致。
func intOr0(m map[string]any, key string) int64 {
	f, ok := num(m, key)
	if !ok {
		return 0
	}
	if f > math.MaxInt64 || f < math.MinInt64 {
		return 0
	}
	return int64(f)
}

// messStopToChatFinish Messages stop_reason → Chat finish_reason（查 contentmodel.go
// 的 messStopToChat 表；未登记 → messStopToChatDefault）。
func messStopToChatFinish(reason string) string {
	for _, r := range messStopToChat {
		if r.mess == reason {
			return r.chat
		}
	}
	// end_turn / stop_sequence / pause_turn / compaction / 缺省
	return messStopToChatDefault
}

// messStopToGeminiFinish Messages stop_reason → Gemini finishReason（查
// contentmodel.go 的 messStopToGemini 表；未登记 → messStopToGeminiDefault）。
//
// **不经** chat 词表：`MAX_TOKENS` 喂 geminiFinishReason 会掉成 OTHER（它认的是
// chat 的 `length`），`pause_turn` 等值也没有 chat 等价物（spec gemini-to-mess §4.3）。
func messStopToGeminiFinish(reason string) string {
	for _, r := range messStopToGemini {
		if r.mess == reason {
			return r.gemini
		}
	}
	return messStopToGeminiDefault
}

// chatFinishFromIncomplete Responses incomplete_details.reason → Chat finish_reason
// （查 contentmodel.go 的 stopMapIncomplete 表；未登记 → stopDefaultIncomplete）。
func chatFinishFromIncomplete(reason string) string {
	for _, r := range stopMapIncomplete {
		if r.incomplete == reason {
			return r.chat
		}
	}
	// max_output_tokens / max_messages / 缺 reason
	return stopDefaultIncomplete.chat
}

// geminiFinishFromIncomplete Responses incomplete_details.reason → Gemini
// finishReason（同一张 stopMapIncomplete 表的 gemini 列；**不经** chat 词表，
// 见 stopRow 的注释）。未登记/缺 reason → OTHER。
func geminiFinishFromIncomplete(reason string) string {
	for _, r := range stopMapIncomplete {
		if r.incomplete == reason {
			return r.gemini
		}
	}
	return stopDefaultIncomplete.gemini
}

// messStopFromIncomplete Responses incomplete_details.reason → Messages stop_reason
// （同一张 stopMapIncomplete 表的 mess 列）。
func messStopFromIncomplete(reason string) string {
	for _, r := range stopMapIncomplete {
		if r.incomplete == reason {
			return r.mess
		}
	}
	return stopDefaultIncomplete.mess
}

// marshalAny 任意值 → JSON 字符串（失败 → "{}"）；function_call arguments
// 恒为字符串，这是其唯一合法表达。
func marshalAny(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// toolCallID 工具调用匹配键（修复）：Responses 规范中 function_call 项含
// 两个 ID——id（item id，fc_ 格式）与 call_id（工具调用匹配键，call_ 格式，
// function_call_output 必须按它回匹配）。对外暴露/内部合成的工具调用 ID 一律
// call_id 优先、item id 兜底（缺失防御），否则客户端回传的匹配键与上游不符，
// 多轮工具调用链断裂（上游 400 或静默断链）。
func toolCallID(im map[string]any) string {
	if id, ok := str(im, "call_id"); ok && id != "" {
		return id
	}
	id, _ := str(im, "id")
	return id
}

// parseJSON 解析 JSON 字符串 → any；解析失败/非字符串 → 空对象。
func parseJSON(v any) any {
	if s, ok := v.(string); ok && s != "" {
		var out any
		if err := json.Unmarshal([]byte(s), &out); err == nil {
			return out
		}
	}
	return map[string]any{}
}

// joinStrings 字符串数组拼接。
func joinStrings(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	var out strings.Builder
	out.WriteString(parts[0])
	for _, p := range parts[1:] {
		out.WriteString(sep + p)
	}
	return out.String()
}
