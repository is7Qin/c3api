// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// gemini 桩的三条契约（spec gemini-native-passthrough §5.3/§5.4 的对手面）：
// 动作由**最后一个** `:` 之后决定（模型名可含 `:`）、流式按 `?alt=sse` 二选一、
// countTokens 是确定性 totalTokens。网关侧用例依赖这些形状，改这里等于改契约。

// TestGeminiHandler_generateContent 非流式：GenerateContentResponse 的必备外形
// （candidates[0].content.parts[0].text + usageMetadata + modelVersion），
// 且 `v1beta` 前缀与裸 `models/` 前缀都被接受。
func TestGeminiHandler_generateContent(t *testing.T) {
	for _, path := range []string{
		"/v1beta/models/gemini-2.5-pro:generateContent",
		"/models/gemini-2.5-pro:generateContent",
	} {
		rec := httptest.NewRecorder()
		geminiHandler(rec, httptest.NewRequest("POST", path, strings.NewReader(`{"contents":[]}`)), geminiOpts{})

		require.Equal(t, 200, rec.Code, path)
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"), path)
		body := rec.Body.String()
		require.Equal(t, "x", gjson.Get(body, "candidates.0.content.parts.0.text").String(), path)
		require.Equal(t, "STOP", gjson.Get(body, "candidates.0.finishReason").String(), path)
		require.Equal(t, 30, int(gjson.Get(body, "usageMetadata.totalTokenCount").Int()), path)
		require.Equal(t, "gemini-2.5-pro", gjson.Get(body, "modelVersion").String(), path)
	}
}

// TestGeminiHandler_streamGenerateContent 流式：`?alt=sse` ⇒ N 个 data 帧（末帧带
// usageMetadata + finishReason）；缺省 ⇒ 官方 JSON 数组（网关不追加 alt=sse 的
// 唯一可能来源）。
func TestGeminiHandler_streamGenerateContent(t *testing.T) {
	// 模型名带 `:`：动作必须是**最后**一段（否则 `a:b` 会被切成模型 `a`）。
	path := "/v1beta/models/a:b:streamGenerateContent?alt=sse"
	rec := httptest.NewRecorder()
	geminiHandler(rec, httptest.NewRequest("POST", path, strings.NewReader(`{}`)), geminiOpts{chunks: 3})

	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
	frames := sseDataLines(rec.Body.String())
	require.Len(t, frames, 3)
	require.Equal(t, "a:b", gjson.Get(frames[0], "modelVersion").String(), "模型名里的 `:` 不是动作分隔符")
	require.Equal(t, 30, int(gjson.Get(frames[2], "usageMetadata.totalTokenCount").Int()), "末帧带累计用量")
	require.Equal(t, "STOP", gjson.Get(frames[2], "candidates.0.finishReason").String())

	arrayPath := "/v1beta/models/gemini-2.5-pro:streamGenerateContent"
	rec = httptest.NewRecorder()
	geminiHandler(rec, httptest.NewRequest("POST", arrayPath, strings.NewReader(`{}`)), geminiOpts{chunks: 2})
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.True(t, gjson.Parse(rec.Body.String()).IsArray(), "缺省 alt=sse ⇒ JSON 数组：%s", rec.Body.String())
	require.Len(t, gjson.Parse(rec.Body.String()).Array(), 2)
}

// TestGeminiHandler_countTokens 确定性 totalTokens（同一请求体恒同一答案），
// 且不带 usageMetadata（网关据此证明该端点零计费）。
func TestGeminiHandler_countTokens(t *testing.T) {
	const body = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	path := "/v1beta/models/gemini-2.5-pro:countTokens"

	first := httptest.NewRecorder()
	geminiHandler(first, httptest.NewRequest("POST", path, strings.NewReader(body)), geminiOpts{})
	require.Equal(t, 200, first.Code)
	n := int(gjson.Get(first.Body.String(), "totalTokens").Int())
	require.Positive(t, n, "totalTokens 必须必出（CountTokensResponse 的唯一承诺）：%s", first.Body.String())
	require.False(t, gjson.Get(first.Body.String(), "usageMetadata").Exists(), "countTokens 响应不含 usageMetadata")

	second := httptest.NewRecorder()
	geminiHandler(second, httptest.NewRequest("POST", path, strings.NewReader(body)), geminiOpts{})
	require.Equal(t, first.Body.String(), second.Body.String(), "确定性：同一请求体同一答案")
}

// TestGeminiHandler_rejectsUnknownActionAndInjection 未知动作/缺模型 ⇒ 404 google
// 信封；注入面（429）在动作解析之前生效。
func TestGeminiHandler_rejectsUnknownActionAndInjection(t *testing.T) {
	for _, path := range []string{
		"/v1beta/models/gemini-2.5-pro:embedContent", // 未实现的动作
		"/v1beta/models/:generateContent",            // 空模型名
		"/v1beta/models/gemini-2.5-pro",              // 无动作
	} {
		rec := httptest.NewRecorder()
		geminiHandler(rec, httptest.NewRequest("POST", path, strings.NewReader(`{}`)), geminiOpts{})
		require.Equal(t, 404, rec.Code, path)
		require.Equal(t, "NOT_FOUND", gjson.Get(rec.Body.String(), "error.status").String(), path)
	}

	req := httptest.NewRequest("POST", "/v1beta/models/gemini-2.5-pro:generateContent", strings.NewReader(`{}`))
	req.Header.Set("X-Goog-Api-Key", "sk-bad")
	rec := httptest.NewRecorder()
	geminiHandler(rec, req, geminiOpts{f429: map[string]bool{"sk-bad": true}})
	require.Equal(t, 429, rec.Code)
	require.Contains(t, rec.Body.String(), "injected 429")
}
