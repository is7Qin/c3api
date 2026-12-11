// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"

	"github.com/is7qin/c3api/internal/domain"
)

// Mess 官方 content block 共 12 型：text / thinking / redacted_thinking / tool_use
// + 8 个服务端工具块（server_tool_use / web_search_tool_result /
// web_fetch_tool_result / code_execution_tool_result /
// bash_code_execution_tool_result / text_editor_code_execution_tool_result /
// tool_search_tool_result / container_upload）。后 8 型在 gemini 的 part 里没有
// 任何载体（gemini 只有 text / inlineData / fileData / functionCall /
// functionResponse 五种 part），统一落到**一个固定族键** `server_tool_use`
// （spec §4.5）。族键而不是每型一键：块型由上游版本控制，拼进计数键会让包级
// dropCounters 无界（P7b 评审 Critical 的同型禁止项）。
// messToGeminiResponse Anthropic Messages 响应 → Gemini GenerateContentResponse
// （非流式；spec gemini-to-mess §4.3）。
//
// map-based（响应侧除 chat→resp 外全是 map-based，别"统一"）。组装与 T1/T2a 同形
// （同一个 `geminiUsageMetadata` 构造点、同一个 `candidates[0]` 信封），差异只在
// **上游形状**：
//
//   - `content[]` **12 型全覆盖**（官方 content block 并集）：`text` → text part；
//     `thinking` → `{"text":…,"thought":true}` + 计数 `thoughtSignature`（gemini
//     的 part 没有签名承载位）；`redacted_thinking` → 计数丢弃（加密块不可读）；
//     `tool_use` → `{"functionCall":{"name":…,"args":<input 对象>}}` + 计数
//     `tool_call_id`（gemini 的 functionCall 没有 id）；其余 8 型 → 计数
//     `server_tool_use`。**未知块型**也算服务端族（不猜、不漏计）。
//   - `stop_reason` → `finishReason`：查 **`messStopToGemini` 表**（唯一真源；
//     **不经** chat 词表——`MAX_TOKENS` 喂 `geminiFinishReason` 会掉 OTHER）。
//   - usage：`promptTokenCount` 必须是 **gross**
//     （`respInputGross(input_tokens, cache_read, cache_creation)`——mess 的
//     `input_tokens` 是 net）、`candidatesTokenCount = output_tokens`、
//     `cachedContentTokenCount = cache_read_input_tokens`（非 0 才写）；
//     `thoughtsTokenCount` 不下发；`it+ot==0` ⇒ 不写 `usageMetadata`
//     （0 值等于告诉客户端「零消耗」）。
//   - `modelVersion` 写上游 model，随后由 proxy 的改写层同源换成客户端模型
//     （`rewriteResponseModelJSON`，与两个既有 gemini 响应面同一出口）。
func messToGeminiResponse(body []byte) ([]byte, error) {
	msg, err := decodeObj(body)
	if err != nil {
		return nil, err
	}
	// 显式传 dir：本文件服务**只**这一个方向，但计数方向必须来自调用方常量而
	// 不是 `geminiDir`（T2a 的 v2 评审 I6：写死 gemini_to_chat 会把计数挂错
	// 方向，线上永为 0）。
	parts := messContentToGeminiParts(msg, domain.ProtocolConvertGeminiToMess)
	if len(parts) == 0 {
		// 空应答仍给一个空 text part（Gemini 客户端对 `content.parts:[]` 的渲染
		// 与对空串不同，后者才是"无内容"的合法表达——与两个既有响应面同口径）。
		parts = append(parts, map[string]any{"text": ""})
	}
	cand := map[string]any{
		"content": map[string]any{"parts": parts, "role": "model"},
		"index":   0,
	}
	if reason, ok := str(msg, "stop_reason"); ok && reason != "" {
		cand["finishReason"] = messStopToGeminiFinish(reason)
	}
	out := map[string]any{"candidates": []any{cand}}
	if u, ok := msg["usage"].(map[string]any); ok && u != nil {
		it, ot := intOr0(u, "input_tokens"), intOr0(u, "output_tokens")
		if it+ot > 0 {
			cr := intOr0(u, "cache_read_input_tokens")
			cc := intOr0(u, "cache_creation_input_tokens")
			// gross 与 net 的换算唯一实现在 respInputGross（buildLog 同源）。
			out["usageMetadata"] = geminiUsageMetadata(respInputGross(it, cr, cc), ot, cr)
		}
	}
	if model, ok := str(msg, "model"); ok && model != "" {
		out["modelVersion"] = model
	}
	return json.Marshal(out)
}

// messContentToGeminiParts Mess 的 `content[]` → gemini parts[]（thought → text →
// functionCall，与流式终止帧同序：Gemini 客户端把 thought part 当正文前缀）。
func messContentToGeminiParts(msg map[string]any, dir domain.ProtocolConvert) []any {
	blocks, ok := arr(msg, "content")
	if !ok {
		return nil
	}
	var (
		thoughts []any
		texts    []any
		calls    []any
	)
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok || bm == nil {
			continue
		}
		switch typ, _ := str(bm, "type"); typ {
		case "text":
			if t, ok := str(bm, "text"); ok && t != "" {
				texts = append(texts, map[string]any{"text": t})
			}
		case "thinking":
			if s, ok := str(bm, "thinking"); ok && s != "" {
				thoughts = append(thoughts, map[string]any{"text": s, "thought": true})
			}
			if sig, ok := str(bm, "signature"); ok && sig != "" {
				// gemini 的 part 有 thoughtSignature 字段，但那是**请求面**跨协议
				// 往返用的客户端位；响应面回放上游签名会把它当成客户端生成的
				// 完整性凭据（未验证客户端是否回传，spec §3 UNVERIFIED）⇒ 计数。
				noteRespDrop(dir, string(geminiUnsupThoughtSignature))
			}
		case "redacted_thinking":
			// 加密思考块不可读（base64 密文），gemini 无载体；键复用既有字面
			// （mess→chat 方向已有同一事件值，§4.5）。
			noteRespDrop(dir, "redacted_thinking")
		case "tool_use":
			calls = append(calls, messToolUseToGeminiPart(bm, dir))
		case "":
			// 无 type 的块无法归类：计数后丢（不猜）。
			noteRespDrop(dir, string(geminiUnsupServerToolUse))
		default:
			// 8 个服务端工具块型（含未来新增的型）统一归因。
			noteRespDrop(dir, string(geminiUnsupServerToolUse))
		}
	}
	parts := make([]any, 0, len(thoughts)+len(texts)+len(calls))
	parts = append(parts, thoughts...)
	parts = append(parts, texts...)
	parts = append(parts, calls...)
	return parts
}

// messToolUseToGeminiPart tool_use 块 → `{"functionCall":{name,args}}`。
//
// `input` 是 JSON 对象（Mess 的 tool_use.input 必须是对象）⇒ 直接作为 gemini 的
// `args` Struct；非对象/缺失 → `{}` + 计数（不把标量塞进 Struct 字段）。
func messToolUseToGeminiPart(bm map[string]any, dir domain.ProtocolConvert) map[string]any {
	name, _ := str(bm, "name")
	if id, ok := str(bm, "id"); ok && id != "" {
		// gemini 的 functionCall 没有 id（请求面按 name + 出现序回配）：丢弃必须
		// 可见（键复用既有字面，与 T1/T2a 的 `tool_call_id` 同事件）。
		noteRespDrop(dir, "tool_call_id")
	}
	args, ok := bm["input"].(map[string]any)
	if !ok || args == nil {
		if _, exists := bm["input"]; exists {
			noteRespDrop(dir, "tool_arguments_nonjson")
		}
		args = map[string]any{}
	}
	return map[string]any{"functionCall": map[string]any{"name": name, "args": args}}
}
