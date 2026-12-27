// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
)

// 本文件是**格式感知错误信封**的唯一写出层（spec gemini-client-chat §4.4）。
//
// 为什么不新增 `geminiSink`：今天的信封有 4 种形状，且散落在 guardPipeline /
// handleSelectError / 4xx 收尾 / 耗尽收尾 / 转换失败 / 读体校验六类调用点上；
// 「按 sink 类型多态」要再造一条 sink 分派链，而 `sink.(*wsSink)` 的类型断言
// 结构（WS 语义）必须原样保留。做法改成：为**每种既有形状**加一个格式感知
// 包装 helper——
//   - 非 gemini 分支**原样调用今天的写出函数、原参数**（逐字节不变，A16 钉住）；
//   - gemini 分支写 google 信封
//     `{"error":{"code":<int>,"message":M,"status":<GOOGLE_STATUS>}}`。
//
// 唯一入口纪律：除本文件与 `geminiErrorPayload`/`geminiWriteStreamError`（流内
// 错误帧，经 `geminiFrameWriter` 编码，见 gemini.go）之外，不得再写第二个 google
// 信封构造点。

// geminiStatus HTTP 状态码 → google `error.status` 词（spec A18 的七个词 +
// 其余按 google 官方 status 表）。未知码 → UNKNOWN（不吞成 INTERNAL：UNKNOWN
// 明确表示"网关没有为该码定义语义"，比伪装成 500 更诚实）。
func geminiStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusPaymentRequired:
		return "FAILED_PRECONDITION"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusRequestEntityTooLarge:
		return "FAILED_PRECONDITION"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case 499:
		return "CANCELLED"
	case http.StatusInternalServerError:
		return "INTERNAL"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	}
	return "UNKNOWN"
}

// writeGeminiEnvelope google 错误信封（所有 gemini 写出的**唯一**构造点）。
func writeGeminiEnvelope(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"code":    status,
		"message": msg,
		"status":  geminiStatus(status),
	}})
}

func quotaErrorDetail() map[string]string {
	return map[string]string{"type": "rate_limit_error", "message": domain.ResponsesQuotaMessage}
}

func quotaEnvelope(format domain.RequestFormat) map[string]any {
	body := map[string]any{"error": quotaErrorDetail()}
	if format == domain.FormatAnthropic {
		body["type"] = "error"
	}
	return body
}

// writeMessageOnlyError 形状 1：`{"error":{"message":M}}`（读体校验/转换失败）。
func writeMessageOnlyError(w http.ResponseWriter, format domain.RequestFormat, status int, msg string) {
	if format == domain.FormatGemini {
		writeGeminiEnvelope(w, status, msg)
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg}})
}

// writeGatewayTypeError 形状 2：`{"error":{"message":M,"type":"gateway_error"}}`
// （guardPipeline 四点 + handleSelectError 三分支 + 耗尽兜底）。
//
// **必须收哨兵指针**：`writeErr` 对 `errBodies` 的 pointer-keyed 预编码表做查表，
// 传 `&formatError{…}` 新建指针必然 miss（退化成一次性 json 编码）。既有哨兵
// （errInvalidKey/errTooMany/…）必须原样透传。
func writeGatewayTypeError(w http.ResponseWriter, format domain.RequestFormat, e *formatError) {
	if format == domain.FormatGemini {
		writeGeminiEnvelope(w, e.status, e.msg)
		return
	}
	writeErr(w, e)
}

// writeUpstreamTypeError 形状 3：`{"error":{"message":M,"type":"upstream_error"}}`。
func writeUpstreamTypeError(w http.ResponseWriter, format domain.RequestFormat, status int, msg string) {
	if format == domain.FormatGemini {
		writeGeminiEnvelope(w, status, msg)
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
}

// writeInvalidRequestError 形状 4：`{"error":{"type":"invalid_request_error",…}}`
// （有状态字段在 chat 目标不可承载时的既有 400）。
func writeInvalidRequestError(w http.ResponseWriter, format domain.RequestFormat, status int, msg string) {
	if format == domain.FormatGemini {
		writeGeminiEnvelope(w, status, msg)
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": msg}})
}

// writePrecheckError 缺价预检 402：非 gemini 走哨兵（保住预编码快路径），
// gemini → 402 FAILED_PRECONDITION。
func writePrecheckError(w http.ResponseWriter, format domain.RequestFormat) {
	if format == domain.FormatGemini {
		writeGeminiEnvelope(w, errNoPrice.status, errNoPrice.msg)
		return
	}
	writeErr(w, errNoPrice)
}

// writePassthrough 上游 4xx 原文透传：非 gemini 保持今天的「有体透传原文 /
// 空体兜底 upstream_error」两态（与 httpSink.writeUpstreamRejection 逐字节一致）；
// gemini **不透 chat 原文**（客户端是 Gemini 协议，透传 chat body 只会让它解不动），
// 统一 google 信封 + `msg`（调用方按 rule.UnifiedMessage 判定给定制文案还是固定文案）。
func writePassthrough(w http.ResponseWriter, format domain.RequestFormat, status int, body []byte, msg string) {
	if format == domain.FormatGemini {
		if msg == "" {
			msg = "upstream rejected request"
		}
		writeGeminiEnvelope(w, status, msg)
		return
	}
	if len(body) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": "upstream rejected request", "type": "upstream_error",
	}})
}
