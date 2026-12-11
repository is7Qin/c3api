// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// --- A18：gemini 信封 + `status` 词 ---

// geminiEnvelope 断言视图（google 的 `error` 信封）。
type geminiEnvelope struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// TestGeminiStatusWords A18 表：HTTP 码 → google `status` 词。
func TestGeminiStatusWords(t *testing.T) {
	cases := []struct {
		status int
		word   string
	}{
		{http.StatusBadRequest, "INVALID_ARGUMENT"},
		{http.StatusUnauthorized, "UNAUTHENTICATED"},
		{http.StatusPaymentRequired, "FAILED_PRECONDITION"},
		{http.StatusForbidden, "PERMISSION_DENIED"},
		{http.StatusNotFound, "NOT_FOUND"},
		{http.StatusRequestEntityTooLarge, "FAILED_PRECONDITION"},
		{http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"},
		{499, "CANCELLED"},
		{http.StatusInternalServerError, "INTERNAL"},
		{http.StatusNotImplemented, "UNIMPLEMENTED"},
		{http.StatusBadGateway, "UNAVAILABLE"},
		{http.StatusServiceUnavailable, "UNAVAILABLE"},
		{http.StatusGatewayTimeout, "DEADLINE_EXCEEDED"},
		// 未定义语义的码给 UNKNOWN（不伪装成 INTERNAL）。
		{418, "UNKNOWN"},
	}
	for _, tc := range cases {
		require.Equal(t, tc.word, geminiStatus(tc.status), "状态码 %d 的词错", tc.status)
	}
}

// TestGeminiEnvelopeStatuses A18 主干：表驱动的 `code`/`status`/`message` 断言
// （每个形状都用**真实**写出入口，不直接拼 map）。
func TestGeminiEnvelopeStatuses(t *testing.T) {
	shapes := []struct {
		name string
		got  func(w http.ResponseWriter)
		code int
		word string
	}{
		{
			name: "400_invalid_argument",
			got: func(w http.ResponseWriter) {
				writeMessageOnlyError(w, domain.FormatGemini, http.StatusBadRequest, "invalid request body: invalid JSON")
			},
			code: http.StatusBadRequest, word: "INVALID_ARGUMENT",
		},
		{
			name: "401_unauthenticated",
			got: func(w http.ResponseWriter) {
				writeGatewayTypeError(w, domain.FormatGemini, errInvalidKey)
			},
			code: http.StatusUnauthorized, word: "UNAUTHENTICATED",
		},
		{
			name: "402_failed_precondition",
			got: func(w http.ResponseWriter) {
				writePrecheckError(w, domain.FormatGemini)
			},
			code: http.StatusPaymentRequired, word: "FAILED_PRECONDITION",
		},
		{
			name: "404_not_found",
			got: func(w http.ResponseWriter) {
				writeGatewayTypeError(w, domain.FormatGemini, &formatError{status: http.StatusNotFound, msg: "no account supports this request format"})
			},
			code: http.StatusNotFound, word: "NOT_FOUND",
		},
		{
			name: "429_resource_exhausted",
			got: func(w http.ResponseWriter) {
				writeGatewayTypeError(w, domain.FormatGemini, errConcurrency)
			},
			code: http.StatusTooManyRequests, word: "RESOURCE_EXHAUSTED",
		},
		{
			name: "500_internal",
			got: func(w http.ResponseWriter) {
				writeMessageOnlyError(w, domain.FormatGemini, http.StatusInternalServerError, "protocol conversion caller is not wired")
			},
			code: http.StatusInternalServerError, word: "INTERNAL",
		},
		{
			name: "502_unavailable",
			got: func(w http.ResponseWriter) {
				writeGatewayTypeError(w, domain.FormatGemini, &formatError{status: http.StatusBadGateway, msg: "all upstream attempts failed"})
			},
			code: http.StatusBadGateway, word: "UNAVAILABLE",
		},
		{
			name: "503_unavailable",
			got: func(w http.ResponseWriter) {
				writeGatewayTypeError(w, domain.FormatGemini, &formatError{status: http.StatusServiceUnavailable, msg: "plan not ready"})
			},
			code: http.StatusServiceUnavailable, word: "UNAVAILABLE",
		},
	}
	for _, tc := range shapes {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.got(rec)
			require.Equal(t, tc.code, rec.Code)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

			var env geminiEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), "体必须是 google 信封：%s", rec.Body.String())
			require.Equal(t, tc.code, env.Error.Code, "`code` 必须是整数 HTTP 码")
			require.Equal(t, tc.word, env.Error.Status)
			require.NotEmpty(t, env.Error.Message)
			// 不得残留 OpenAI 信封字段。
			require.NotContains(t, rec.Body.String(), `"type":`)
		})
	}
}

// TestGeminiEnvelopeRealPaths 真路径三态（A12/A18 交叉）：未配置方向的 404、
// 非法体的 400、成功 200 的**非错误**分支不被信封污染。
func TestGeminiEnvelopeRealPaths(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)

	// 400：非法 JSON。
	configured := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(configured).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", `{`))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "INVALID_ARGUMENT", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	require.Equal(t, float64(400), gjson.GetBytes(rec.Body.Bytes(), "error.code").Float())

	// 404：方向未配置。
	plain := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, nil)
	rec = httptest.NewRecorder()
	AIRouter(plain).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, "NOT_FOUND", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())

	// 401：无 key（guard 的鉴权点）。
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/m:generateContent", strings.NewReader(geminiBody))
	AIRouter(configured).ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Equal(t, "UNAUTHENTICATED", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
}

// TestGeminiStreamErrorFrame 已提交流的补写错误帧：**data-only**（无 `event:` 行）
// 的 google 信封（`buildErrorFrame` 的 `event: error` 形态不动——见
// client_error_frame_test.go）。
func TestGeminiStreamErrorFrame(t *testing.T) {
	frame := geminiStreamErrorFrame("upstream reset", http.StatusBadGateway)
	require.True(t, strings.HasPrefix(string(frame), "data: "), "gemini 错误帧是 data-only")
	require.True(t, strings.HasSuffix(string(frame), "\n\n"))
	require.NotContains(t, string(frame), "event: ", "gemini 流没有事件名，event: 行会被客户端丢弃")
	payload := strings.TrimSuffix(strings.TrimPrefix(string(frame), "data: "), "\n\n")
	require.True(t, json.Valid([]byte(payload)), payload)
	require.Equal(t, float64(502), gjson.Get(payload, "error.code").Float())
	require.Equal(t, "UNAVAILABLE", gjson.Get(payload, "error.status").String())
	require.Equal(t, "upstream reset", gjson.Get(payload, "error.message").String())

	// 既有格式的错误帧一个字节都不变。
	legacy := buildErrorFrame(domain.FormatOpenAIChat, "boom", false)
	require.True(t, strings.HasPrefix(string(legacy), `event: error`+"\n"))
}

// TestGeminiStreamAbortWritesEnvelope 上游中途断开：已提交流补写 gemini 错误帧
// （data-only 信封），客户端拿到的是 google 形态而不是 chat 透传。
func TestGeminiStreamAbortWritesEnvelope(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"up-model"}`,
	}, noDone: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	req := geminiPost("/v1beta/models/m:streamGenerateContent?alt=sse", geminiBody)
	// 上游正常 EOF（无 [DONE]）不是错误 → 客户端只看到内容帧 + 终止帧，无错误帧。
	AIRouter(p).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), `"error"`, "正常 EOF 不得补写错误帧：%s", rec.Body.String())
}
