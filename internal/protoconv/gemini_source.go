// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// gemini 上游**响应**的共享解析基座（spec chat-to-gemini §4.5/§4.6）。
//
// 反向（gemini 客户端 → 上游 X）的解析面在 `gemini_in.go`（请求）与
// `gemini_chat_resp.go`/`gemini_chat_stream.go`（**发射** gemini 帧）；本文件是
// **消费** gemini 帧的那一面：parts 投影、停因表、usage 口径、工具槽位各一份，
// 供三个 gemini 上游方向（chat / resp / mess 客户端）共用——本切片只有 chat。
//
// 与既有 `geminiRespToolSlot`（gemini_resp_stream.go，resp 客户端方向）**分属两个
// 方向**，不得互相复用（spec §4.6 明确点名）。

// 响应面丢弃键（spec §7 固定字符串清单）。
const (
	geminiRespDropInlineData       = "parts_inline_data"
	geminiRespDropFileData         = "parts_file_data"
	geminiRespDropExecutableCode   = "parts_executable_code"
	geminiRespDropCodeResult       = "parts_code_execution_result"
	geminiRespDropThoughtSignature = "thought_signature"
	geminiRespDropPromptFeedback   = "prompt_feedback_block"
	geminiRespDropDoneMarker       = "done_marker"
	geminiRespDropToolAnomaly      = "finish_reason_tool_anomaly"
	geminiRespDropDegraded         = "finish_reason_degraded"
)

// geminiPart 一个 part 的投影：文本 / 思考标记 / 函数调用（三者可同时为空 ⇒
// 该 part 无载体，由调用方按计数键归因）。
type geminiPart struct {
	text    string // parts[].text
	thought bool   // thought:true ⇒ chat 的 reasoning_content
	fnName  string // functionCall.name（空 = 不是函数调用）
	fnArgs  string // functionCall.args 的紧凑 JSON 文本（对象，缺失 ⇒ "{}"）
	// unsupported 该 part 无载体的归因键（"" = 有载体或已计过）。
	unsupported string
}

// geminiCandidate 一个候选（对应 chat 的 choices[i]）。
type geminiCandidate struct {
	index  int64
	parts  []geminiPart
	finish string // finishReason 原值（未翻译）
}

// geminiSource gemini GenerateContentResponse 的投影（非流式整帧与流式单帧同源）。
type geminiSource struct {
	candidates    []geminiCandidate
	hasCandidates bool
	modelVersion  string
	// blockReason promptFeedback.blockReason（内容被策略拦下、无候选时出现）。
	blockReason string
	prompt      int64 // promptTokenCount（gross）
	out         int64 // candidatesTokenCount
	thoughts    int64 // thoughtsTokenCount（并入 completion）
	cached      int64 // cachedContentTokenCount
	usageKnown  bool
}

// parseGeminiSource 解析一个 GenerateContentResponse（gjson 直读字节；非流式与
// 流式单帧共用这一份实现）。
func parseGeminiSource(body []byte, dir domain.ProtocolConvert) geminiSource {
	var s geminiSource
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return s
	}
	s.modelVersion = root.Get("modelVersion").String()
	s.blockReason = root.Get("promptFeedback.blockReason").String()
	if u := root.Get("usageMetadata"); u.IsObject() {
		s.usageKnown = true
		s.prompt = u.Get("promptTokenCount").Int()
		s.out = u.Get("candidatesTokenCount").Int()
		s.thoughts = u.Get("thoughtsTokenCount").Int()
		s.cached = u.Get("cachedContentTokenCount").Int()
	}
	cands := root.Get("candidates")
	if !cands.IsArray() || len(cands.Array()) == 0 {
		return s
	}
	s.hasCandidates = true
	s.candidates = make([]geminiCandidate, 0, len(cands.Array()))
	for i, c := range cands.Array() {
		gc := geminiCandidate{index: int64(i), finish: c.Get("finishReason").String()}
		if idx := c.Get("index"); idx.Type == gjson.Number {
			gc.index = idx.Int()
		}
		if parts := c.Get("content.parts"); parts.IsArray() {
			for _, p := range parts.Array() {
				gc.parts = append(gc.parts, decodeGeminiPart(p, dir))
			}
		}
		s.candidates = append(s.candidates, gc)
	}
	return s
}

// decodeGeminiPart part 投影的**唯一**实现（text/thought/functionCall 三态 +
// 其余 part 归固定键计数）。
func decodeGeminiPart(p gjson.Result, dir domain.ProtocolConvert) geminiPart {
	part := geminiPart{}
	if t := p.Get("text"); t.Type == gjson.String {
		part.text = t.Str
	}
	if th := p.Get("thought"); th.Type == gjson.True {
		part.thought = true
	}
	// thoughtSignature 无 chat 载体（不可读的加密签名）：按 part 计一次。
	if sig := p.Get("thoughtSignature"); sig.Type == gjson.String && sig.Str != "" {
		noteRespDrop(dir, geminiRespDropThoughtSignature)
	}
	if fc := p.Get("functionCall"); fc.IsObject() {
		part.fnName = fc.Get("name").String()
		args := fc.Get("args")
		if args.IsObject() {
			part.fnArgs = args.Raw
		} else {
			part.fnArgs = "{}"
		}
		if part.fnName == "" {
			// 无名函数调用无法映射成 chat 的 tool_calls：显式计数（族键）。
			part.fnName = ""
			part.unsupported = geminiRespDropToolAnomaly
		}
		return part
	}
	switch {
	case p.Get("inlineData").Exists():
		part.unsupported = geminiRespDropInlineData
	case p.Get("fileData").Exists():
		part.unsupported = geminiRespDropFileData
	case p.Get("executableCode").Exists():
		part.unsupported = geminiRespDropExecutableCode
	case p.Get("codeExecutionResult").Exists():
		part.unsupported = geminiRespDropCodeResult
	}
	return part
}

// geminiFinishRow 停因表一行：gemini finishReason → chat finish_reason（+ 可选丢弃
// 计数键——被降级/异常归因的停因必须可见，否则线上只看到"莫名 stop"）。
type geminiFinishRow struct {
	gem  string
	chat string
	drop string
}

// geminiFinishToChat gemini 官方 `Candidate.finishReason` 枚举**全 23 值**登记
// （来源：discovery `Candidate.finishReason.enum`；spec §4.5 逐值裁决）。
// 未登记值 → stop（不计数）。
var geminiFinishToChat = []geminiFinishRow{
	{"STOP", "stop", ""},
	{"MAX_TOKENS", "length", ""},
	// 策略拦截族：内容被安全/版权/语言/名单/版权/隐私/图片策略拦下 ⇒ 客户端侧的
	// 语义是 content_filter（不是正常结束，也不是上游故障）。
	{"SAFETY", "content_filter", ""},
	{"RECITATION", "content_filter", ""},
	{"LANGUAGE", "content_filter", ""},
	{"BLOCKLIST", "content_filter", ""},
	{"PROHIBITED_CONTENT", "content_filter", ""},
	{"SPII", "content_filter", ""},
	{"IMAGE_SAFETY", "content_filter", ""},
	{"IMAGE_PROHIBITED_CONTENT", "content_filter", ""},
	{"IMAGE_RECITATION", "content_filter", ""},
	{"PUP_LIMITED_DISABLED", "content_filter", ""},
	// 工具调用异常族：上游承认这轮工具调用坏了 ⇒ 不能标 tool_calls（假成功），
	// 落 stop 并计数（客户端至少能渲染已产出的内容）。
	{"MALFORMED_FUNCTION_CALL", "stop", geminiRespDropToolAnomaly},
	{"UNEXPECTED_TOOL_CALL", "stop", geminiRespDropToolAnomaly},
	{"TOO_MANY_TOOL_CALLS", "stop", geminiRespDropToolAnomaly},
	// 降级族：模型侧产出异常/能力性无图/续写未完成/签名缺失——都不是拦截，
	// 落 stop 并计数。
	{"MALFORMED_RESPONSE", "stop", geminiRespDropDegraded},
	{"ESCALATION", "stop", geminiRespDropDegraded},
	{"IMAGE_OTHER", "stop", geminiRespDropDegraded},
	{"NO_IMAGE", "stop", geminiRespDropDegraded},
	{"CONTINUATION", "stop", geminiRespDropDegraded},
	{"MISSING_THOUGHT_SIGNATURE", "stop", geminiRespDropDegraded},
	{"OTHER", "stop", ""},
	{"FINISH_REASON_UNSPECIFIED", "stop", ""},
}

// geminiChatFinishOf finishReason → chat finish_reason（唯一翻译点）。
// hasToolCall=true 时优先 tool_calls：parts 里有 functionCall 说明这轮真给出了调用，
// 停因写 stop 会让客户端丢掉"要执行工具"的语义。
func geminiChatFinishOf(reason string, dir domain.ProtocolConvert, hasToolCall bool) string {
	if hasToolCall {
		return "tool_calls"
	}
	for _, r := range geminiFinishToChat {
		if r.gem == reason {
			if r.drop != "" {
				noteRespDrop(dir, r.drop)
			}
			return r.chat
		}
	}
	// 未登记值：不冒充 content_filter，也不虚构 reason（stop = 正常结束）。
	return "stop"
}

// chatUsage 投影相关：gemini usageMetadata → chat 的四分量（gross 口径）。
//
// promptTokenCount 官方即"含缓存的总额"（gross）；thoughtsTokenCount 是输出的一部分
// （官方把它单列，但 completion 语义上包含它）⇒ completion = candidates + thoughts。
func (s geminiSource) chatTokenUsage() chatUsage {
	return chatUsage{gross: s.prompt, cached: s.cached, out: s.out + s.thoughts}
}

// geminiSourceToolSlot gemini 源方向的函数调用槽位分配（**本包新增单点**）。
//
// gemini 的 functionCall 是**完整对象**（无 index、无分片），chat 的 tool_calls 却按
// `index` 归并、且要求 id 在全流稳定 ⇒ 槽位按**出现序**分配，同一帧内的多个调用
// 拿到连续 index。与既有 `geminiRespToolSlot`（resp 客户端方向的 output_index 归并）
// 语义不同，故不复用。
type geminiSourceToolSlot struct {
	n int64
}

// next 分配下一个槽位：返回 chat 的 tool_calls index 与稳定 id（`call_<n>`）。
func (t *geminiSourceToolSlot) next() (int64, string) {
	idx := t.n
	t.n++
	return idx, "call_" + strconv.FormatInt(idx, 10)
}
