// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import "encoding/json"

// chatToGeminiResponse Chat Completions 响应 → Gemini GenerateContentResponse
// （非流式；客户端说 Gemini、上游只说 chat 时使用）。
//
// map-based（响应侧除 chat→resp 外全是 map-based，别"统一"）：
//   - `candidates[0]`：content.parts（thought / text / functionCall）+ finishReason
//   - index；多候选 `choices[1..]` 无对应**回程**载体（chat 的上游通常 n=1；
//     真出现多候选时按 matrix D4 丢弃并计数）；
//   - `usageMetadata` 三落点的唯一实现在 geminiUsageMetadata（流式共用）：
//     `promptTokenCount` **gross**（chat 的 prompt_tokens 含缓存命中，官方口径
//     一致）、`candidatesTokenCount`、`cachedContentTokenCount`、
//     `totalTokenCount = prompt + candidates`（上游 total 一律丢弃，本仓不变量）；
//   - `modelVersion` 写上游 model，随后由 proxy 的改写层同源换成客户端模型
//     （`model`/`response.model` 同一出口，spec §4.8）。
func chatToGeminiResponse(body []byte) ([]byte, error) {
	msg, err := decodeObj(body)
	if err != nil {
		return nil, err
	}
	choice := chatChoice0(msg, geminiDir)
	inner := chatMessageOf(choice)
	cand := map[string]any{
		"content": map[string]any{
			"parts": chatToGeminiParts(inner),
			"role":  "model",
		},
		"index": 0,
	}
	if fr := geminiFinishReason(chatFinishReason(choice)); fr != "" {
		cand["finishReason"] = fr
	}
	out := map[string]any{"candidates": []any{cand}}
	if u, ok := msg["usage"].(map[string]any); ok && u != nil {
		out["usageMetadata"] = geminiUsageMetadata(
			intOr0(u, "prompt_tokens"),
			intOr0(u, "completion_tokens"),
			chatCachedTokens(u),
		)
	}
	if model, ok := str(msg, "model"); ok && model != "" {
		out["modelVersion"] = model
	}
	return json.Marshal(out)
}

// chatToGeminiParts assistant message → parts[]（thought → text → functionCall，
// 与流式终止帧同序）。
//
// 丢弃计数（matrix D4）：chat 的 `tool_calls[].id` 在 Gemini 无载体（官方
// functionCall.id 是可选扩展，本切片不生成——请求面按 name + 顺序回配）。
func chatToGeminiParts(inner map[string]any) []any {
	parts := make([]any, 0, 4)
	if t, ok := str(inner, "reasoning_content"); ok && t != "" {
		// includeThoughts 的响应面落点：上游给了思考正文就下发
		// `thought:true` 的 part（请求面的 includeThoughts 已按无载体计数）。
		parts = append(parts, map[string]any{"text": t, "thought": true})
	}
	if t, ok := str(inner, "content"); ok && t != "" {
		parts = append(parts, map[string]any{"text": t})
	}
	if tcs, ok := arr(inner, "tool_calls"); ok {
		for _, tc := range tcs {
			tcm, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			parts = append(parts, chatToolToGeminiPart(tcm))
		}
	}
	if len(parts) == 0 {
		// 空应答仍给一个空 text part：Gemini 客户端对 `content.parts:[]` 的渲染
		// 与对空串不同，后者才是"无内容"的合法表达（与 chatToMessBlocks 同口径）。
		parts = append(parts, map[string]any{"text": ""})
	}
	return parts
}

// chatToolToGeminiPart chat tool_call → `{"functionCall":{name,args}}`。
// arguments 是 JSON **字符串**，Gemini 的 args 是 Struct 对象 ⇒ 解析成对象；
// 非对象/非法 JSON → `{}` 并计数（不把字符串塞进对象字段）。
func chatToolToGeminiPart(tcm map[string]any) map[string]any {
	name := ""
	argsRaw := ""
	if fn, ok := tcm["function"].(map[string]any); ok && fn != nil {
		name, _ = str(fn, "name")
		argsRaw, _ = str(fn, "arguments")
	}
	if id, ok := str(tcm, "id"); ok && id != "" {
		noteRespDrop(geminiDir, "tool_call_id")
	}
	args := map[string]any{}
	if argsRaw != "" {
		if err := json.Unmarshal([]byte(argsRaw), &args); err != nil {
			noteRespDrop(geminiDir, "tool_arguments_nondjson")
			args = map[string]any{}
		}
	}
	return map[string]any{"functionCall": map[string]any{"name": name, "args": args}}
}

// chatCachedTokens chat usage 的缓存命中分量（`prompt_tokens_details.cached_tokens`）。
func chatCachedTokens(u map[string]any) int64 {
	d, ok := u["prompt_tokens_details"].(map[string]any)
	if !ok || d == nil {
		return 0
	}
	return intOr0(d, "cached_tokens")
}

// geminiUsageMetadata Gemini `usageMetadata` 的**唯一**构造点（流式与非流式
// 共用；第二份实现会让两条车道的 total 口径漂移）。
//
// 口径（spec §4.7 / matrix §4.3 已裁决）：
//   - promptTokenCount = it **gross**（含 cached；官方注释即"含缓存"）——
//     **禁止**传净额（proxy 的 usageTuple.it 是 net，读它就成了少报）；
//   - candidatesTokenCount = ot（thoughts 已在上游并入 completion_tokens）；
//   - cachedContentTokenCount 只在非 0 时下发；
//   - totalTokenCount = it + ot，**不自带上游 totalTokenCount**
//     （`thoughtsTokenCount` 不下发：它是 output 的一部分，形态未知）。
func geminiUsageMetadata(it, ot, cached int64) map[string]any {
	u := map[string]any{
		"promptTokenCount":     it,
		"candidatesTokenCount": ot,
		"totalTokenCount":      it + ot,
	}
	if cached != 0 {
		u["cachedContentTokenCount"] = cached
	}
	return u
}

// geminiFinishReason chat finish_reason → Gemini finishReason（spec §5.2 五值：
// stop→STOP、length→MAX_TOKENS、content_filter→SAFETY、tool_calls|function_call
// →STOP（有 functionCall part 时）、**未知→OTHER**）。
//
// 未知值不吞成 STOP：那会让客户端把"上游给了个我们不认识的原因"误读成正常结束。
func geminiFinishReason(chat string) string {
	switch chat {
	case "stop", "tool_calls", "function_call":
		return "STOP"
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	case "":
		return "" // 空 = 省略字段（增量帧没有 finishReason，spec §5.3）
	}
	return "OTHER"
}
