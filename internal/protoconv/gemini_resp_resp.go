// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"
	"errors"

	"github.com/is7qin/c3api/internal/domain"
)

// errResponsesFailed upstream 在 200 体里宣告 status=failed（非流式）。归类为
// 转换错误：proxy 的错误面按客户端协议出信封（gemini → google 信封），本条不做
// 任何协议形状猜测，也不透上游 error.message 原文。
var errResponsesFailed = errors.New("responses upstream reported status=failed")

// respToGeminiResponse OpenAI Responses 响应 → Gemini GenerateContentResponse
// （非流式；spec gemini-to-resp §4.4）。
//
// map-based：响应侧除 chat→resp 外全是 map-based（根 AGENTS.md CONVENTIONS 的
// 有意不对称，别"统一"）。组装与 T1 的 chatToGeminiResponse 同形（同一个
// geminiUsageMetadata 构造点、同一个 candidates[0] 信封），差异只在**上游形状**：
//
//   - `output[]`：`message` → text part（`output_text.text`；`refusal` 无载体 ⇒
//     计数丢弃）；`reasoning` → `thought:true` part（`summary[].text`，空则跳过）；
//     `function_call` → `functionCall{name,args}`（`arguments` 是 JSON **字符串**，
//     解成对象；`call_id` 在 Gemini 无载体 ⇒ 计数丢弃——请求面靠 name + 顺序回配）；
//     其余 item（宿主工具/图片生成）按 `tool_item_<type>` 归因（与 chat 目标同表）。
//   - `status`：completed → STOP；incomplete → 查 `stopMapIncomplete` 的 **gemini
//     列**（`geminiFinishFromIncomplete`，**不经** chat 词表）；failed → 返回错误
//     （非 200 语义，由 proxy 的错误面按 `geminiStatus` 出 google 信封——本包
//     不 import proxy，故不在这里造信封）。
//   - usage：`promptTokenCount = input_tokens`（**gross**；计费面 usageTuple 的 it
//     是 net，两套口径不得混用）、`candidatesTokenCount = output_tokens`、
//     `cachedContentTokenCount = input_tokens_details.cached_tokens`（非 0 才写）；
//     `it+ot==0` ⇒ 不写 `usageMetadata`（0 值等于告诉客户端「零消耗」）。
//   - `modelVersion` 写上游 model，随后由 proxy 的 rewriteResponseModelJSON 同源
//     换成客户端模型（与 T1 同一出口）。
func respToGeminiResponse(body []byte) ([]byte, error) {
	msg, err := decodeObj(body)
	if err != nil {
		return nil, err
	}
	status, _ := str(msg, "status")
	switch status {
	case "failed":
		// 上游宣告失败：绝不能伪造成 STOP 让客户端当成功。错误文案固定（不透
		// 上游 error.message 原文——错误面归一化在 proxy，见 rule/engine.go）。
		return nil, errResponsesFailed
	}
	parts := respOutputToGeminiParts(msg, domain.ProtocolConvertGeminiToResp)
	if len(parts) == 0 {
		// 空应答仍给一个空 text part（与 chatToGeminiParts 同口径：`parts:[]`
		// 与「无内容」不是一回事）。
		parts = append(parts, map[string]any{"text": ""})
	}
	cand := map[string]any{
		"content": map[string]any{"parts": parts, "role": "model"},
		"index":   0,
	}
	var finish string
	switch status {
	case "incomplete":
		reason := ""
		if d, ok := msg["incomplete_details"].(map[string]any); ok && d != nil {
			reason, _ = str(d, "reason")
		}
		finish = geminiFinishFromIncomplete(reason)
	case "completed":
		finish = "STOP"
	}
	if finish != "" {
		cand["finishReason"] = finish
	}
	out := map[string]any{"candidates": []any{cand}}
	if u, ok := msg["usage"].(map[string]any); ok && u != nil {
		it, ot := intOr0(u, "input_tokens"), intOr0(u, "output_tokens")
		if it+ot > 0 {
			var cached int64
			if d, ok := u["input_tokens_details"].(map[string]any); ok && d != nil {
				cached = intOr0(d, "cached_tokens")
			}
			out["usageMetadata"] = geminiUsageMetadata(it, ot, cached)
		}
	}
	if model, ok := str(msg, "model"); ok && model != "" {
		out["modelVersion"] = model
	}
	return json.Marshal(out)
}

// respOutputToGeminiParts resp 的 `output[]` → gemini parts[]（thought → text →
// functionCall，与流式终止帧同序：Gemini 客户端把 thought part 当正文前缀）。
func respOutputToGeminiParts(msg map[string]any, dir domain.ProtocolConvert) []any {
	items, ok := arr(msg, "output")
	if !ok {
		return nil
	}
	var (
		thoughts []any
		texts    []any
		calls    []any
	)
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok || m == nil {
			continue
		}
		switch typ, _ := str(m, "type"); typ {
		case "message":
			for _, p := range respMessageTextParts(m, dir) {
				texts = append(texts, p)
			}
		case "reasoning":
			for _, s := range respReasoningSummaries(m) {
				thoughts = append(thoughts, map[string]any{"text": s, "thought": true})
			}
		case "function_call":
			if part := respFunctionCallToGeminiPart(m, dir, msg["status"] == "incomplete"); part != nil {
				calls = append(calls, part)
			}
		case "":
			// 无 type 的 item 无法归类：计数后丢（不猜）。
			noteRespDrop(dir, "output_item")
		default:
			// 宿主工具/图片生成 item 在 gemini 无载体：走与 chat 目标同一张
			// toolItemDropFields 表归因（非三类返回 false → 记通用键）。
			if !noteToolItemDrop(dir, typ) {
				noteRespDrop(dir, "output_item")
			}
		}
	}
	parts := make([]any, 0, len(thoughts)+len(texts)+len(calls))
	parts = append(parts, thoughts...)
	parts = append(parts, texts...)
	parts = append(parts, calls...)
	return parts
}

// respMessageTextParts message item 的 content[] → text parts（refusal 无载体 ⇒
// 计数丢弃；非文本部件整块丢）。
func respMessageTextParts(m map[string]any, dir domain.ProtocolConvert) []any {
	var out []any
	if s, ok := str(m, "content"); ok {
		// 非规范上游（content 是字符串）：按单段文本处理。
		if s != "" {
			out = append(out, map[string]any{"text": s})
		}
		return out
	}
	blocks, ok := arr(m, "content")
	if !ok {
		return nil
	}
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok || bm == nil {
			continue
		}
		typ, _ := str(bm, "type")
		switch typ {
		case "output_text":
			if t, ok := str(bm, "text"); ok && t != "" {
				out = append(out, map[string]any{"text": t})
			}
		case "refusal":
			// Gemini 的 part 没有 refusal 载体（文本通道只有 text）：计数后丢。
			noteRespDrop(dir, "refusal")
		default:
			noteRespDrop(dir, "message_part")
		}
	}
	return out
}

// respReasoningSummaries reasoning item 的 `summary[].text`（空则跳过；非规范
// 形态的 `content[].text` 兜底——部分上游把思考正文放在 content 里）。
func respReasoningSummaries(m map[string]any) []string {
	var out []string
	for _, key := range [...]string{"summary", "content"} {
		arrs, ok := arr(m, key)
		if !ok {
			continue
		}
		for _, s := range arrs {
			sm, ok := s.(map[string]any)
			if !ok || sm == nil {
				continue
			}
			if t, ok := str(sm, "text"); ok && t != "" {
				out = append(out, t)
			}
		}
		if len(out) > 0 {
			break // summary 命中就够，别把 content 里的重复正文再发一遍
		}
	}
	return out
}

// respFunctionCallToGeminiPart function_call item → `{"functionCall":{name,args}}`。
// `arguments` 是 JSON **字符串**（Gemini 的 args 是 Struct 对象）⇒ 解成对象；
// 非法参数通常回退为 `{}`；截断轮不能凭空构造可执行调用。
func respFunctionCallToGeminiPart(m map[string]any, dir domain.ProtocolConvert, incomplete bool) map[string]any {
	args := map[string]any{}
	if raw, _ := str(m, "arguments"); incomplete || raw != "" {
		if err := json.Unmarshal([]byte(raw), &args); err != nil || (incomplete && args == nil) {
			noteRespDrop(dir, "tool_arguments_nonjson")
			if incomplete {
				return nil
			}
			args = map[string]any{}
		}
	}
	name, _ := str(m, "name")
	if id, ok := str(m, "call_id"); ok && id != "" {
		// Gemini 的 functionCall 没有 call id（请求面按 name + 出现序回配）：
		// 丢弃必须可见。
		noteRespDrop(dir, "call_id")
	}
	return map[string]any{"functionCall": map[string]any{"name": name, "args": args}}
}
