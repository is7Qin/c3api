// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// --- A10 / A11：gemini 流式的两种编码 + usage 口径 ---

// geminiStreamFrames 上游 chat 流式帧（role → content → finish+usage）。
func geminiChatFrames() []string {
	return []string{
		`{"choices":[{"delta":{"content":"he","role":"assistant"},"index":0}],"id":"c1","model":"up-model"}`,
		`{"choices":[{"delta":{"content":"llo"},"index":0}],"id":"c1","model":"up-model"}`,
		// 标准帧序：finish_reason → usage(末帧) → [DONE]。finish_reason 帧不产帧
		// （P6 #3），用量由紧随其后的 usage 帧吸收、在终止帧一次给出。
		`{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"c1","model":"up-model"}`,
		`{"choices":[],"id":"c1","model":"up-model","usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`,
	}
}

// TestGeminiStreamArrayMode A10：无 `?alt=sse` → JSON 数组。
//
// 判据：`Content-Type: application/json`、首 `[` 尾 `]`、逗号分隔、**无**
// `data:`/`event:` 前缀、**无** `: keepalive` 注释帧（由「整体是合法 JSON」机械
// 证明——任何注释帧都会让它不合法）。
func TestGeminiStreamArrayMode(t *testing.T) {
	up := &geminiUpstream{frames: geminiChatFrames()}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	// 上游必须被告知 streaming：gemini 的 stream 在 URL，上游 chat 只认 body 的
	// `"stream":true`——漏注入时上游回非流式体，客户端拿到空数组（静默降级）。
	require.True(t, gjson.GetBytes(up.body, "stream").Bool(),
		"上游 chat body 必须带 \"stream\":true：%s", up.body)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"),
		"数组模式必须是 application/json（不得复用 writeSSEHeaders）")
	raw := rec.Body.String()
	require.True(t, strings.HasPrefix(raw, "["), "首字符必须是 `[`：%q", raw[:min(len(raw), 40)])
	require.True(t, strings.HasSuffix(raw, "]"), "末字符必须是 `]`")
	require.NotContains(t, raw, "data: ")
	require.NotContains(t, raw, "event: ")
	require.NotContains(t, raw, ": keepalive")
	require.NotContains(t, raw, "[DONE]")
	require.True(t, json.Valid([]byte(raw)), "整体必须是合法 JSON 数组：%s", raw)

	var frames []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &frames))
	require.Len(t, frames, 3, "两个文本帧 + 终止帧（finish_reason/usage 帧不各自产帧）")
	require.Equal(t, "model", gjson.Get(raw, "0.candidates.0.content.role").String())
	require.Equal(t, float64(0), gjson.Get(raw, "0.candidates.0.index").Float(),
		"每帧 candidates[0].index 必须是 0")
	require.Equal(t, "STOP", gjson.Get(raw, fmt.Sprintf("%d.candidates.0.finishReason", len(frames)-1)).String(),
		"终止帧必须带 finishReason")
	require.True(t, gjson.Get(raw, fmt.Sprintf("%d.usageMetadata", len(frames)-1)).Exists(),
		"终止帧必须带 usageMetadata")
	// P6 #3：任何帧都不得出现伪造的 0 用量；`finishReason` 只在终止帧出现一次。
	for i := range frames {
		if !gjson.Get(raw, fmt.Sprintf("%d.usageMetadata", i)).Exists() {
			continue
		}
		require.NotZero(t, gjson.Get(raw, fmt.Sprintf("%d.usageMetadata.totalTokenCount", i)).Int(),
			"第 %d 帧写了 0 用量：%s", i, raw)
	}
	require.Equal(t, 1, strings.Count(raw, `"finishReason"`), "finishReason 只出一次：%s", raw)
	// P6 #4：任何帧都不得写空 parts。
	require.NotContains(t, raw, `"parts":[]`, "空 parts 不可渲染：%s", raw)
	require.False(t, gjson.Get(raw, fmt.Sprintf("%d.candidates.0.content", len(frames)-1)).Exists(),
		"无工具调用的终止帧不写 content：%s", raw)
	// 上游 chat 帧的编码字节不得泄漏。
	require.NotContains(t, raw, `"choices"`)
	require.NotContains(t, raw, `"delta"`)
}

// TestGeminiStreamSSEMode `?alt=sse` → 既有 SSE 车道（`data:` 行、无 event 行）。
func TestGeminiStreamSSEMode(t *testing.T) {
	up := &geminiUpstream{frames: geminiChatFrames()}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	raw := rec.Body.String()
	require.NotContains(t, raw, "event: ", "gemini 流没有事件名")
	require.NotContains(t, raw, "[DONE]")
	require.Contains(t, raw, "data: {")
	// 每个 data: 行都是一个完整 GenerateContentResponse。
	dataLines := 0
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		dataLines++
		payload := strings.TrimPrefix(line, "data: ")
		require.True(t, json.Valid([]byte(payload)), "每个 data: 行必须是完整 JSON：%s", payload)
		require.True(t, gjson.Get(payload, "candidates.0.content.role").Exists() ||
			gjson.Get(payload, "candidates.0.finishReason").Exists(), "帧形态错：%s", payload)
	}
	require.GreaterOrEqual(t, dataLines, 3)
}

// TestGeminiStreamIntervalArrayModeOff 数组模式的保活必须关闭（`: keepalive`
// 会破坏 JSON）；SSE 模式沿用既有间隔。
func TestGeminiStreamIntervalArrayModeOff(t *testing.T) {
	require.Zero(t, geminiStreamInterval(30*time.Second, true), "数组模式必须关闭通用保活")
	require.Equal(t, 30*time.Second, geminiStreamInterval(30*time.Second, false), "SSE 模式沿用既有间隔")
}

// TestGeminiStreamNoDoneTerminalCloses `[DONE]` 的终止帧在数组模式下必须**闭合**
// 数组；无 `[DONE]`（正常 EOF）时 relay 的 Terminal 收尾同样闭合且只闭合一次。
func TestGeminiStreamNoDoneTerminalCloses(t *testing.T) {
	up := &geminiUpstream{frames: geminiChatFrames(), noDone: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	raw := rec.Body.String()
	require.True(t, json.Valid([]byte(raw)), "无 [DONE] 的正常 EOF 也必须产出合法数组：%s", raw)
	require.True(t, strings.HasSuffix(raw, "]"))
	require.True(t, strings.HasPrefix(raw, "[{"), "数组必须由 `[` 直接打开首帧（不得重复打开）：%s", raw)

	var frames []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &frames))
	require.Len(t, frames, 3, "两个文本帧 + EOF 终止帧（finish_reason/usage 帧不各自产帧）")
	require.Equal(t, len(frames)-1, strings.Count(raw, "},{"), "帧间只允许一个逗号分隔符")
}

// TestGeminiStreamUsageGross A11：流式 usage 是 **gross**（含缓存），
// `totalTokenCount=it+ot`，不下发 `thoughtsTokenCount`，且纯 usage 帧不产帧、
// 终态不被 0 覆盖。
func TestGeminiStreamUsageGross(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"up-model"}`,
		// 纯 usage 帧：prompt 10 其中缓存 6（净额 4——用净额就是少报）。
		`{"choices":[],"id":"c1","model":"up-model","usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":6}}}`,
	}}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code)
	raw := rec.Body.String()
	// 只允许两帧：内容帧 + 终止帧（纯 usage 帧不产帧）。
	require.Equal(t, 2, strings.Count(raw, "data: "), "纯 usage 帧不得产帧：%s", raw)
	last := raw[strings.LastIndex(raw[:len(raw)-1], "data: ")+len("data: "):]
	last = strings.SplitN(last, "\n", 2)[0]
	require.Equal(t, float64(10), gjson.Get(last, "usageMetadata.promptTokenCount").Float(),
		"promptTokenCount 必须是 gross（含缓存 6），不是净额 4")
	require.Equal(t, float64(4), gjson.Get(last, "usageMetadata.candidatesTokenCount").Float())
	require.Equal(t, float64(14), gjson.Get(last, "usageMetadata.totalTokenCount").Float(), "total = it + ot")
	require.Equal(t, float64(6), gjson.Get(last, "usageMetadata.cachedContentTokenCount").Float())
	require.False(t, gjson.Get(last, "usageMetadata.thoughtsTokenCount").Exists(),
		"不得下发 thoughtsTokenCount（并入 output）")
}

// TestGeminiNonStreamUsageGross 非流式的同口径（含缓存命中）。
func TestGeminiNonStreamUsageGross(t *testing.T) {
	up := &geminiUpstream{reply: []byte(`{"id":"c1","object":"chat.completion","model":"up-model",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14,` +
		`"prompt_tokens_details":{"cached_tokens":6}}}`)}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, float64(10), gjson.GetBytes(rec.Body.Bytes(), "usageMetadata.promptTokenCount").Float(),
		"promptTokenCount 必须是 gross（含缓存），不是净额")
	require.Equal(t, float64(14), gjson.GetBytes(rec.Body.Bytes(), "usageMetadata.totalTokenCount").Float())
	require.False(t, gjson.GetBytes(rec.Body.Bytes(), "usageMetadata.thoughtsTokenCount").Exists())
	// 非流式：上游体**不得**被注入 stream（否则上游回 SSE，非流式解析拿不到 JSON）。
	require.False(t, gjson.GetBytes(up.body, "stream").Bool(), "非流式上游体不得带 stream:true：%s", up.body)
}

// TestGeminiStreamToolCallsFinalFrame 工具调用在 gemini 侧只在终止帧给出完整
// functionCall（chat 的分片 arguments 不拆），finishReason=STOP。
func TestGeminiStreamToolCallsFinalFrame(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"","name":"get_weather"},"id":"call_1","index":0,"type":"function"}]},"index":0}],"id":"c1","model":"up-model"}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"city\":\"SH\"}"},"index":0}]},"finish_reason":"tool_calls","index":0}],"id":"c1","model":"up-model"}`,
	}}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	raw := rec.Body.String()
	require.True(t, json.Valid([]byte(raw)), raw)

	var frames []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &frames))
	last := frames[len(frames)-1]
	cands := last["candidates"].([]any)
	parts := cands[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)
	require.Len(t, parts, 1)
	fc, ok := parts[0].(map[string]any)["functionCall"].(map[string]any)
	require.True(t, ok, "终止帧必须带 functionCall：%v", parts[0])
	require.Equal(t, "get_weather", fc["name"])
	require.Equal(t, "SH", fc["args"].(map[string]any)["city"], "分片 arguments 必须合并后解析成对象")
	require.Equal(t, "STOP", cands[0].(map[string]any)["finishReason"])
	_ = domain.FormatGemini
}
