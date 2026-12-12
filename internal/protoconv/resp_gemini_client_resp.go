// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"encoding/json"

	"github.com/is7qin/c3api/internal/domain"
)

// geminiToRespResponse gemini GenerateContentResponse → Responses 响应（非流式，
// spec resp-mess-to-gemini §4.6.1，T3-1）。
//
// 与流式叶子（`resp_gemini_client_stream.go`）**共用**：
//   - 停因（`geminiFinishToResp`，唯一表 `geminiFinishRows` 的两个 resp 列投影）；
//   - 输出项构造（`geminiRespItems`：reasoning → message → function_call，与流式
//     `output_item.done` 的顺序一致 ⇒ 同一请求两次响应字节可比）；
//   - usage 组合点（`geminiUsageToResp`）。
//
// `model` 不由本函数保证与请求模型一致：非流式的 model 覆盖在 proxy 的
// `rewriteResponseModelJSON`（T3-0 D6 口径），本函数只如实搬运 `modelVersion`。
func geminiToRespResponse(body []byte) ([]byte, error) {
	dir := domain.ProtocolConvertRespToGemini
	src := parseGeminiSource(body, dir)
	items, hasToolCall := geminiRespItems(src, dir)
	status, incomplete, drop := geminiFinishToResp(geminiCand0Finish(src))
	if drop != "" {
		noteRespDrop(dir, drop)
	}
	if src.blockReason != "" && !src.hasCandidates {
		// 内容被上游策略拦下（0 候选）：resp 面的语义是「未完成 + 内容过滤」，
		// 空 output 不是「模型什么都没说」而是「这轮被拒」。
		status, incomplete = "incomplete", "content_filter"
		noteRespDrop(dir, geminiRespDropPromptFeedback)
	}
	_ = hasToolCall // 非流式 resp 面没有 stop 语义（status 由表决定）
	out := map[string]any{
		"id":     geminiRespID(src),
		"object": "response",
		"status": status,
		"model":  src.modelVersion,
		"output": items,
		"usage":  geminiUsageToResp(src),
	}
	if incomplete != "" {
		out["incomplete_details"] = map[string]any{"reason": incomplete}
	}
	return json.Marshal(out)
}

// geminiRespID 客户端 response id：`resp_<responseId>`；上游没给 responseId 时用
// **确定性**常量 `resp_gemini`（不发明随机 id：同一响应重放必须字节相同，且
// golden 可比）。
func geminiRespID(src geminiSource) string {
	if src.responseID == "" {
		return "resp_gemini"
	}
	return "resp_" + src.responseID
}

// geminiRespItemBase 客户端 item id 的合成基（`rs_/msg_/fc_` 前缀 + 本基 + 序号，
// 与 `respItemID`（chat_upstream_resp.go:251）同口径）。
func geminiRespItemBase(src geminiSource) string {
	if src.responseID == "" {
		return "gemini"
	}
	return src.responseID
}

// geminiItemBaseFromID 流式侧：`m.id` 是 `resp_<responseId>`（或 `resp_gemini`），
// 去掉 `resp_` 前缀就是 item id 的基（非流式与流式必须给出同一套 item id）。
func geminiItemBaseFromID(id string) string {
	const prefix = "resp_"
	if len(id) > len(prefix) && id[:len(prefix)] == prefix {
		return id[len(prefix):]
	}
	return id
}

// geminiCand0Finish candidates[0] 的 finishReason（无候选 ⇒ ""）。
func geminiCand0Finish(src geminiSource) string {
	if len(src.candidates) == 0 {
		return ""
	}
	return src.candidates[0].finish
}

// geminiRespItems candidates[0] → resp 的 output[]，顺序固定
// reasoning → message → function_call（与流式收尾同序，见 `chatToRespResponse`
// 的注释）。返回的 bool 表示是否出现过函数调用（流式停因写 tool_use 用；非流式
// resp 面没有该语义）。
//
// part 归因（**不得静默跳过**）：thought 文本折叠进 reasoning 的 summary、普通
// 文本拼进 message 的 output_text、functionCall 产 function_call 项；其余 part
// （inlineData / fileData / executableCode / codeExecutionResult / 无名调用）由
// `decodeGeminiPart` 投影成 unsupported ⇒ 在这里按固定族键计一次。
func geminiRespItems(src geminiSource, dir domain.ProtocolConvert) ([]any, bool) {
	if len(src.candidates) == 0 {
		return []any{}, false
	}
	if len(src.candidates) > 1 {
		// resp 客户端面没有 `n` 载体：多候选只能折叠（计数键与 chat 面
		// `choices_nonzero` 分开，§11-7）。
		noteRespDrop(dir, geminiRespDropCandidatesNonzero)
	}
	base := geminiRespItemBase(src)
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
	items := make([]any, 0, 3+len(calls))
	if len(thinks) > 0 {
		// reasoning item 的 summary 是**多段**（每段一段 summary_text），不做
		// 字符串拼接：resp 客户端按段渲染，拼成一段会丢段边界。
		summary := make([]any, 0, len(thinks))
		for _, t := range thinks {
			summary = append(summary, map[string]any{"type": "summary_text", "text": t})
		}
		items = append(items, map[string]any{
			"id": respItemID("rs_", base, 0), "type": "reasoning", "status": "completed",
			"summary": summary,
		})
	}
	if len(texts) > 0 {
		items = append(items, map[string]any{
			"id": respItemID("msg_", base, 0), "type": "message", "status": "completed",
			"role": "assistant",
			"content": []any{map[string]any{
				"type": "output_text", "text": joinStrings(texts, ""), "annotations": []any{},
			}},
		})
	}
	// 函数调用槽位复用 `geminiSourceToolSlot`（**唯一**的 `call_<n>` 分配器：
	// 非流式与流式必须给出同一套 id，否则客户端无法把两路工具结果对上）。
	slot := geminiSourceToolSlot{}
	for i, p := range calls {
		_, id := slot.next()
		items = append(items, map[string]any{
			"id": respItemID("fc_", base, int64(i)), "type": "function_call", "call_id": id,
			"name": p.fnName, "arguments": p.fnArgs, "status": "completed",
		})
	}
	return items, len(calls) > 0
}

// geminiUsageToResp resp 客户端 usage（**唯一组合点**，流式与非流式共用，
// spec §4.6.1）。
//
//	gross 口径（OpenAI 语义，§11-2）：input_tokens = promptTokenCount（含缓存）
//	input_tokens_details.cached_tokens = cachedContentTokenCount（形状复用既有
//	  `respInputDetails`；**不写** cache_write_tokens —— gemini 无该概念）
//	output_tokens = candidatesTokenCount + thoughtsTokenCount（thoughts 是输出的一部分）
//	output_tokens_details.reasoning_tokens = thoughtsTokenCount（**单列**）
//	total_tokens = input + output（两种既有 resp usage 都写该键）
//
// **必须直读源字段**：`chatTokenUsage` 已把 thoughts 并入 out 且 reasoning 恒 0
// ⇒ 经它算 reasoning_tokens 恒 0（§4.6.1 明令）。net 折算仍在落账侧
// （`usage_extract.go`），本函数是**展示**口径。
func geminiUsageToResp(src geminiSource) map[string]any {
	return geminiRespUsage(src.prompt, src.cached, src.out+src.thoughts, src.thoughts)
}

// geminiRespUsage 流式与非流式共用的 usage 构造（见 `geminiUsageToResp` 的口径
// 说明；流式的四个分量来自 `StreamMapper` 的累计字段）。
func geminiRespUsage(gross, cached, out, thoughts int64) map[string]any {
	return map[string]any{
		"input_tokens":          gross,
		"output_tokens":         out,
		"total_tokens":          gross + out,
		"input_tokens_details":  respInputDetails(cached, 0),
		"output_tokens_details": map[string]any{"reasoning_tokens": thoughts},
	}
}
