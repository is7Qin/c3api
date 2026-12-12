// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"

	"github.com/is7qin/c3api/internal/domain"
)

// geminiToChatResponse Gemini GenerateContentResponse → Chat Completions 响应
// （非流式；spec chat-to-gemini §4.5）。
//
// 结构：`candidates[i]` → `choices[i]`（index 原样、message.role=assistant），
// part 投影唯一实现取自 `gemini_source.go`（text / thought / functionCall，其余
// part 计入固定键）。停因走 `geminiChatFinishOf`（唯一表 `geminiFinishRows`
// 的 `chat` 列投影）；parts 里有 functionCall 时停因优先 `tool_calls`。
//
// 0 候选 + `promptFeedback.blockReason` ⇒ 200 + 单条 `finish_reason:"content_filter"`
// 的空消息（**不伪造内容**，只把「请求被拦」这一事实上报）+ 计
// `prompt_feedback_block`。
func geminiToChatResponse(body []byte) ([]byte, error) {
	dir := domain.ProtocolConvertChatToGemini
	src := parseGeminiSource(body, dir)

	// id 走 BASE 的读取路径（`decodeObjLoose` + `str`，只接受字符串、重复键取
	// **最后一个**）——`chat_to_gemini` 是 T3-0 冻结方向，换成 gjson 会让
	// `{"responseId":123}` / `{"responseId":true}` / 重复键的 `id` 字节变化
	// （P7 评审 Important）。`src.responseID` 只服务本切片新加的两个面。
	id := ""
	if root := decodeObjLoose(body); root != nil {
		id, _ = str(root, "responseId")
	}
	if id == "" {
		// 上游没给响应 id（离线回放/裁剪过的体）：用确定性常量，不引入随机数
		// （同一次上游字节必须产出同一次客户端字节）。
		id = "chatcmpl-gemini"
	}

	out := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": 0,
		"model":   src.modelVersion,
		"choices": geminiChatChoices(src, dir),
	}
	// 内容被策略拦下（无候选）：usage 恒写零值——缺键即漏计费/漏展示。
	usage := src.chatTokenUsage()
	out["usage"] = geminiChatUsageMap(usage)
	return json.Marshal(out)
}

// geminiChatChoices 候选列表 → chat choices。0 候选时按 promptFeedback 归因。
func geminiChatChoices(src geminiSource, dir domain.ProtocolConvert) []any {
	if !src.hasCandidates {
		if src.blockReason != "" {
			noteRespDrop(dir, geminiRespDropPromptFeedback)
			return []any{map[string]any{
				"index": 0, "finish_reason": "content_filter",
				"message": map[string]any{"role": "assistant"},
			}}
		}
		// 既无候选也无 blockReason：仍给一条 choices 元素（chat 客户端按 choices[0]
		// 取值），停因按"上游没给"落 stop（不冒充 content_filter）。
		return []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant"},
		}}
	}
	out := make([]any, 0, len(src.candidates))
	for _, c := range src.candidates {
		msg, hasCall := geminiChatMessage(c, dir)
		out = append(out, map[string]any{
			"index":         c.index,
			"finish_reason": geminiChatFinishOf(c.finish, dir, hasCall),
			"message":       msg,
		})
	}
	return out
}

// geminiChatMessage 单个候选的 parts → chat message（content / reasoning_content /
// tool_calls）；hasCall 决定停因是否写成 tool_calls。
//
// 工具 id 用 `call_<n>`（n = 该候选内的调用出现序）：gemini 的 functionCall 没有
// id，而 chat 要求同一请求内调用与结果 id 配对——字符串本身不参与校验，故按出现
// 序生成即可，且与流式方向的槽位分配同构（`geminiSourceToolSlot`）。
func geminiChatMessage(c geminiCandidate, dir domain.ProtocolConvert) (map[string]any, bool) {
	msg := map[string]any{"role": "assistant"}
	var text, think []string
	var calls []any
	slot := geminiSourceToolSlot{}
	for _, p := range c.parts {
		switch {
		case p.fnName != "":
			_, id := slot.next()
			args := p.fnArgs
			if args == "" {
				args = "{}"
			}
			calls = append(calls, map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": p.fnName, "arguments": args},
			})
		case p.text != "" && p.thought:
			think = append(think, p.text)
		case p.text != "":
			text = append(text, p.text)
		case p.unsupported != "":
			noteRespDrop(dir, p.unsupported)
		}
	}
	msg["content"] = joinStrings(text, "")
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	if len(think) > 0 {
		msg["reasoning_content"] = joinStrings(think, "")
	}
	return msg, len(calls) > 0
}

// geminiChatUsageMap chat 目标的 usage 对象（gross 口径：prompt_tokens 含缓存）。
//
// `total_tokens` 由本函数合成（prompt + completion），**不**用上游
// totalTokenCount：落账侧的 total 另有唯一合成点（buildLog），客户端面按
// prompt+completion 自算，与既有 mess→chat / resp→chat 同口径。
func geminiChatUsageMap(u chatUsage) map[string]any {
	out := map[string]any{
		"prompt_tokens":     u.gross,
		"completion_tokens": u.out,
		"total_tokens":      u.gross + u.out,
	}
	if u.cached > 0 {
		// cached_tokens 只在有缓存命中时写（零值键会诱导客户端以为读缓存了）。
		out["prompt_tokens_details"] = chatPromptDetails(u.cached, 0)
	}
	return out
}

// decodeObjLoose 尽力解码为对象（失败 → nil）：本函数只用来读 `responseId`
// （BASE 的读取路径，只接受字符串 ⇒ 数字/布尔走兜底常量），解析失败不改变响应
// 形状（真正的字段投影走 gjson 的 `parseGeminiSource`）。
func decodeObjLoose(body []byte) map[string]any {
	m, err := decodeObj(body)
	if err != nil {
		return nil
	}
	return m
}
