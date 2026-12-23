// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

// --- A16：其他格式的错误体逐字节不变 ---
//
// 落点：`errors_envelope.go` 的 6 个格式感知 helper 是 gemini 信封的**唯一**写出
// 层；非 gemini 分支必须原样调用今天的写出函数、原参数。判据 = **基线字节对比**：
// 每个形状同时跑「格式感知 helper」与「今天的写出函数」，前者的输出对四格式必须
// 与后者逐字节相同（状态码 + 头 + body），且 gemini 必须是 google 信封。
//
// 覆盖 spec A16 列出的按调用点形状：guard 401／select 429／exhausted 502／
// passthrough 4xx（含**空体**）／conversion 400／读体 400。另加 402 缺价预检
// （`writePrecheckError`，走哨兵保住预编码快路径）。

// nonGeminiFormats 既有四格式（A16 的「其他格式」全集）。
var nonGeminiFormats = []domain.RequestFormat{
	domain.FormatOpenAIChat,
	domain.FormatOpenAIResponses,
	domain.FormatAnthropic,
	domain.FormatOpenAIImages,
}

// responseSnapshot 一次写出的可比较快照（状态码/头/字节）。
type responseSnapshot struct {
	code   int
	header http.Header
	body   string
}

func captureResponse(write func(w http.ResponseWriter)) responseSnapshot {
	rec := httptest.NewRecorder()
	write(rec)
	return responseSnapshot{code: rec.Code, header: rec.Header(), body: rec.Body.String()}
}

// envelopeShapes 六类调用点的「格式感知 helper ↔ 今天的写出函数」对照表。
func envelopeShapes() []struct {
	name string
	// got 走 errors_envelope.go 的格式感知 helper（format 由表驱动注入）。
	got func(w http.ResponseWriter, format domain.RequestFormat)
	// base 是该 format 今天的**逐字节基线**（等价于改动前的调用点代码）。
	base func(w http.ResponseWriter, format domain.RequestFormat)
} {
	passthroughBody := []byte(`{"error":{"message":"upstream says no","type":"invalid_request_error"}}`)
	return []struct {
		name string
		got  func(w http.ResponseWriter, format domain.RequestFormat)
		base func(w http.ResponseWriter, format domain.RequestFormat)
	}{
		{
			name: "guard_401",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeGatewayTypeError(w, format, errInvalidKey)
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) { writeErr(w, errInvalidKey) },
		},
		{
			name: "select_429",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeGatewayTypeError(w, format, errTooMany)
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) { writeErr(w, errTooMany) },
		},
		{
			name: "exhausted_502",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeUpstreamTypeError(w, format, http.StatusBadGateway, "all upstream attempts failed")
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{
					"message": "all upstream attempts failed", "type": "upstream_error",
				}})
			},
		},
		{
			name: "passthrough_4xx",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writePassthrough(w, format, http.StatusBadRequest, passthroughBody, "")
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(passthroughBody)
			},
		},
		{
			name: "passthrough_4xx_empty_body",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writePassthrough(w, format, http.StatusBadRequest, nil, "")
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
					"message": "upstream rejected request", "type": "upstream_error",
				}})
			},
		},
		{
			name: "conversion_400",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeMessageOnlyError(w, format, http.StatusBadRequest,
					"invalid request body: protocol conversion failed: bad input")
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
					"message": "invalid request body: protocol conversion failed: bad input",
				}})
			},
		},
		{
			name: "stateful_fields_400",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeInvalidRequestError(w, format, http.StatusBadRequest, "previous_response_id is not convertible")
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
					"type": "invalid_request_error", "message": "previous_response_id is not convertible",
				}})
			},
		},
		{
			name: "body_400",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeMessageOnlyError(w, format, http.StatusBadRequest, "invalid request body: invalid JSON")
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
					"message": "invalid request body: invalid JSON",
				}})
			},
		},
		{
			// 读体超限（413，哨兵 errBody）：调用点必须把**哨兵指针**交给格式感知
			// helper（新造 formatError 会让 errBodies 预编码表 miss）。
			name: "body_read_413",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writeGatewayTypeError(w, format, errBody)
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) { writeErr(w, errBody) },
		},
		{
			name: "precheck_402",
			got: func(w http.ResponseWriter, format domain.RequestFormat) {
				writePrecheckError(w, format)
			},
			base: func(w http.ResponseWriter, _ domain.RequestFormat) { writeErr(w, errNoPrice) },
		},
	}
}

// TestEnvelopeNonGeminiByteIdentical A16 主体：每个形状 × 四个非 gemini 格式，
// 输出必须与基线**逐字节**相同（状态码/头/body 全比）。
func TestEnvelopeNonGeminiByteIdentical(t *testing.T) {
	for _, shape := range envelopeShapes() {
		for _, format := range nonGeminiFormats {
			t.Run(shape.name+"/"+string(format), func(t *testing.T) {
				got := captureResponse(func(w http.ResponseWriter) { shape.got(w, format) })
				base := captureResponse(func(w http.ResponseWriter) { shape.base(w, format) })
				require.Equal(t, base.code, got.code, "状态码漂移")
				require.Equal(t, base.header, got.header, "响应头漂移")
				require.Equal(t, base.body, got.body, "错误体字节漂移：%s", got.body)
			})
		}
	}
}

// TestEnvelopeGeminiIsGoogleShape 同一批形状 × gemini：必须是 google 信封
// （`code` 为整数 HTTP 码、`status` 为大写词、`message` 非空），且**不含**任何
// OpenAI 信封字段（`type`/`error.message` 之外的 chat 痕迹）。
func TestEnvelopeGeminiIsGoogleShape(t *testing.T) {
	for _, shape := range envelopeShapes() {
		t.Run(shape.name, func(t *testing.T) {
			got := captureResponse(func(w http.ResponseWriter) { shape.got(w, domain.FormatGemini) })
			require.Equal(t, "application/json", got.header.Get("Content-Type"))
			var env struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
					Status  string `json:"status"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(got.body), &env), "必须是单层 google 信封：%s", got.body)
			require.Equal(t, got.code, env.Error.Code, "`code` 必须等于 HTTP 状态码")
			require.NotEmpty(t, env.Error.Message)
			require.Equal(t, geminiStatus(got.code), env.Error.Status)
			require.Empty(t, env.Error.Type, "gemini 信封不得带 OpenAI 的 `type` 字段")
		})
	}
}

// TestEnvelopeGeminiPassthroughDoesNotLeakChatBody 上游 chat 4xx 的原文**不透**
// 给 gemini 客户端（客户端解不动 chat 错误体，spec §5.8）。
func TestEnvelopeGeminiPassthroughDoesNotLeakChatBody(t *testing.T) {
	body := []byte(`{"error":{"message":"upstream says no","type":"invalid_request_error"}}`)
	got := captureResponse(func(w http.ResponseWriter) {
		writePassthrough(w, domain.FormatGemini, http.StatusBadRequest, body, "quota exceeded")
	})
	require.Equal(t, http.StatusBadRequest, got.code)
	require.NotContains(t, got.body, "upstream says no")
	require.Contains(t, got.body, "quota exceeded", "定制文案（rule.UnifiedMessage）必须透给客户端")
	require.Contains(t, got.body, `"status":"INVALID_ARGUMENT"`)
}

// TestSelectErrorGeminiPatchEnvelopes `handleSelectError` 的三个分支都要落到
// gemini 信封（哨兵必须原样透传：不能新建 formatError 让 errBodies 预编码表 miss）。
func TestSelectErrorGeminiPatchEnvelopes(t *testing.T) {
	p := &Proxy{}
	cases := []struct {
		name string
		err  error
		code int
		word string
	}{
		{"no_available", api.ErrNoAvailable, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"},
		{"attempts_exhausted", api.ErrAttemptsExhausted, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"},
		{"plan_not_ready", api.ErrPlanNotReady, http.StatusServiceUnavailable, "UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			p.handleSelectError(rec, tc.err, domain.FormatGemini, 0)
			require.Equal(t, tc.code, rec.Code)
			require.Equal(t, tc.word, gjson.Get(rec.Body.String(), "error.status").String())
			require.Equal(t, "1", rec.Header().Get("Retry-After"))
		})
	}
	// 非 gemini 仍走今天的哨兵写出（含预编码快路径）。
	rec := httptest.NewRecorder()
	p.handleSelectError(rec, api.ErrNoAvailable, domain.FormatOpenAIChat, 0)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, `{"error":{"message":"no available account","type":"gateway_error"}}`+"\n", rec.Body.String())
}
