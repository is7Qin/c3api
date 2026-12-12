// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"

	"github.com/is7qin/c3api/internal/domain"
)

// geminiToMessResponse gemini GenerateContentResponse → Anthropic Messages 响应
// （非流式，spec resp-mess-to-gemini §4.6.2，T3-2）。
//
// 与流式叶子（`mess_gemini_client_stream.go`）共用：
//   - 停因 `geminiStopToMess`（唯一表 `geminiFinishRows` 的 `messStop` 列投影，
//     `tool_use` 优先）；
//   - content 块构造（`geminiMessBlocks`：thinking → text → tool_use，与流式块序
//     一致）；块级 unsupported part 的计数也在那里（**不得静默跳过**）；
//   - usage 走既有 `messUsageOf`（net 口径，**字段集合唯一实现**，§11-3）。
func geminiToMessResponse(body []byte) ([]byte, error) {
	dir := domain.ProtocolConvertMessToGemini
	src := parseGeminiSource(body, dir)
	blocks, hasToolCall := geminiMessBlocks(src, dir)
	stop, drop := geminiStopToMess(geminiCand0Finish(src), hasToolCall)
	if drop != "" {
		noteRespDrop(dir, drop)
	}
	if src.blockReason != "" && !src.hasCandidates {
		// 内容被上游策略拦下（0 候选）：mess 面的语义是 refusal（不是空回答）。
		stop = "refusal"
		noteRespDrop(dir, geminiRespDropPromptFeedback)
	}
	out := map[string]any{
		"id":            "msg_" + geminiRespItemBase(src),
		"type":          "message",
		"role":          "assistant",
		"model":         src.modelVersion,
		"content":       blocks,
		"stop_reason":   stop,
		"stop_sequence": nil, // gemini 不下发停在哪条 stopSequence 上 ⇒ 不发明
		// net 口径（Anthropic 语义，§11-3）：input = gross - cached - write；
		// 输出含 thoughts；cache_creation 恒 0（gemini 无该概念）。
		"usage": messUsageOf(geminiChatUsageOf(src), dir),
	}
	return json.Marshal(out)
}

// geminiChatUsageOf 源投影 → chatUsage 四分量（gemini 的 gross/prompt + cached +
// candidates+thoughts 输出）。
//
// **不是第二份 usage 换算**：`chatUsage` 是响应源的中性四分量，net 折算与客户端
// 形状各自由 `messUsageOf`/`usage_extract.go` 承担（§4.6.2 的「字段集合必须与
// messUsageOf 一致」就是靠复用同一个构造函数保证）。
func geminiChatUsageOf(src geminiSource) chatUsage {
	return chatUsage{gross: src.prompt, cached: src.cached, out: src.out + src.thoughts}
}

// geminiMessBlocks candidates[0] → mess 的 content[]，块序固定
// thinking → text → tool_use（与流式 content_block_start 的出现序一致）。
//
// 归因（**不得静默跳过**，§4.6.2 脚注）：
//
//	thought 文本   → {"type":"thinking","thinking":…}（**不写 signature**：gemini
//	                 没有 Anthropic 的签名通道，凭空造一个会让客户端回传时被拒）
//	普通文本       → {"type":"text","text":…}
//	functionCall   → {"type":"tool_use",id:"call_<n>",name,input}
//	其余 part      → decodeGeminiPart 的 unsupported 族键各计一次
func geminiMessBlocks(src geminiSource, dir domain.ProtocolConvert) ([]any, bool) {
	blocks := []any{}
	if len(src.candidates) == 0 {
		return blocks, false
	}
	if len(src.candidates) > 1 {
		noteRespDrop(dir, geminiRespDropCandidatesNonzero)
	}
	var thinks, texts []string
	var calls []geminiPart
	for _, p := range src.candidates[0].parts {
		switch {
		case p.fnName != "":
			calls = append(calls, p)
		case p.text != "" && p.thought:
			thinks = append(thinks, p.text)
		case p.text != "":
			texts = append(texts, p.text)
		case p.unsupported != "":
			noteRespDrop(dir, p.unsupported)
		}
	}
	if len(thinks) > 0 {
		blocks = append(blocks, map[string]any{"type": "thinking", "thinking": joinStrings(thinks, "")})
	}
	if len(texts) > 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": joinStrings(texts, "")})
	}
	// 槽位复用 `geminiSourceToolSlot`（唯一的 `call_<n>` 分配器，流式同源）。
	slot := geminiSourceToolSlot{}
	for _, p := range calls {
		_, id := slot.next()
		blocks = append(blocks, map[string]any{
			"type": "tool_use", "id": id, "name": p.fnName, "input": geminiToolInput(p.fnArgs),
		})
	}
	return blocks, len(calls) > 0
}

// geminiToolInput functionCall.args 的原始 JSON 文本 → mess tool_use 的 input 对象。
// args 由 `decodeGeminiPart` 保证是紧凑 JSON（缺失 ⇒ `{}`）；解不出来退回空对象
// （宁可给空入参也不给半截 JSON：客户端会按 JSON 解析失败报错）。
func geminiToolInput(args string) map[string]any {
	in := map[string]any{}
	if args != "" {
		if err := json.Unmarshal([]byte(args), &in); err != nil {
			return map[string]any{}
		}
	}
	return in
}
