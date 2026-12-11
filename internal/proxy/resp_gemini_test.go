// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// resp → gemini 上游（spec resp-mess-to-gemini §4.6.1 / T3-1）的**接线级**用例：
// 真实路由（AIRouter）+ 真实 convertedCaller，只把上游换成 `geminiNativeUpstream`。
//
// 映射语义的逐帧断言在 internal/protoconv（resp_gemini_*_test.go）；这里只判接线
// 事实：① 出站 wire 面（路径/`alt=sse`/`x-goog-api-key`/剥离 model+stream）；
// ② 客户端拿到 resp 形态的响应与流；③ 落账口径（gross 输入折净额、输出含
// thoughts、拦截为 0）。

// newRespGeminiTestProxy 模板支持 gemini（上游），组级方向 = resp_to_gemini。
func newRespGeminiTestProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	return newConvertedTestProxyLogs(t, upstream, []domain.RequestFormat{domain.FormatGemini},
		[]domain.ProtocolConvert{domain.ProtocolConvertRespToGemini}, &captureLogStore{}, 30*time.Second)
}

// newRespGeminiTestProxyLogs 同上，注入用量捕获。
func newRespGeminiTestProxyLogs(t *testing.T, upstream string, store *captureLogStore) *Proxy {
	t.Helper()
	return newConvertedTestProxyLogs(t, upstream, []domain.RequestFormat{domain.FormatGemini},
		[]domain.ProtocolConvert{domain.ProtocolConvertRespToGemini}, store, 30*time.Second)
}

// respGeminiBody 最小 resp 客户端请求（字符串 input，够走完整转换链路）。
const respGeminiBody = `{"model":"gpt-4o","instructions":"be nice","input":"hi"}`

// respGeminiPost 构造打到 /v1/responses 的客户端请求。
func respGeminiPost(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	return req
}

// TestRespToGeminiNonStreamTransport A10：非流式出站 wire 面 + 客户端响应形状 +
// A11 落账（gross 10 折净额、输出 4+2 thoughts = 6）。
func TestRespToGeminiNonStreamTransport(t *testing.T) {
	// fixture 显式带 `cachedContentTokenCount:3`：没有它时 gross == net，落账断言
	// 写成 gross 也全绿（P7 评审 Minor）——缓存分量是**唯一**能区分两套口径的输入。
	up := &geminiNativeUpstream{reply: []byte(`{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"cachedContentTokenCount":3,"totalTokenCount":16},"modelVersion":"gemini-2.5-pro","responseId":"r1"}`)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newRespGeminiTestProxyLogs(t, srv.URL, store)

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, respGeminiPost(respGeminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	path, query, hdr, body := up.captured(t)
	require.Equal(t, "/v1beta/models/gpt-4o:generateContent", path, "模型在 URL、非流式动作")
	require.Empty(t, query, "非流式不得带 alt=sse")
	require.NotContains(t, query, "key=", "凭据只在头")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"), "gemini 上游鉴权头")
	require.Empty(t, hdr.Get("Authorization"), "不得同时发 Authorization")
	require.False(t, gjson.GetBytes(body, "model").Exists(), "出网体不得含 model：%s", body)
	require.False(t, gjson.GetBytes(body, "stream").Exists(), "出网体不得含 stream：%s", body)
	require.Equal(t, "hi", gjson.GetBytes(body, "contents.0.parts.0.text").String())
	require.Equal(t, "be nice", gjson.GetBytes(body, "systemInstruction.parts.0.text").String())

	// 客户端响应是 resp 形态（不是 gemini 的 GenerateContentResponse）。
	out := rec.Body.Bytes()
	require.Equal(t, "response", gjson.GetBytes(out, "object").String())
	require.Equal(t, "completed", gjson.GetBytes(out, "status").String())
	require.Equal(t, "hi", gjson.GetBytes(out, "output.0.content.0.text").String())
	require.Equal(t, int64(10), gjson.GetBytes(out, "usage.input_tokens").Int(),
		"客户端面 input 是 **gross**（缓存命中的 3 也计入，与上游 promptTokenCount 同口径）")
	require.Equal(t, int64(3), gjson.GetBytes(out, "usage.input_tokens_details.cached_tokens").Int(),
		"缓存分量在客户端面单列（否则 gross 无法解释）")
	require.Equal(t, int64(6), gjson.GetBytes(out, "usage.output_tokens").Int(), "4 + 2 thoughts")
	require.NotContains(t, rec.Body.String(), "thoughtsTokenCount",
		"gemini 的 usage 键名不得漏给 resp 客户端（thoughts 已并入 output_tokens）")

	// A11 落账：净额输入（gross 10 − 缓存 3 = 7）、输出含 thoughts、model 非空。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, int64(7), lg.InputTokens, "落账面必须是 **net**（10 gross − 3 cache_read）")
	require.Equal(t, int64(6), lg.OutputTokens)
	require.Equal(t, int64(16), lg.TotalTokens)
	require.Equal(t, "gpt-4o", lg.Model, "usage_logs.model 非空")
}

// TestRespToGeminiStreamTransport A10：流式 `alt=sse` 只加一次（无其它参数 ⇒ `?`）、
// 出站体同样剥离 model/stream、客户端拿到 resp 事件流且终态恰好一次。
func TestRespToGeminiStreamTransport(t *testing.T) {
	up := &geminiNativeUpstream{frames: []string{
		`{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro","responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"index":0}],"responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"text":"llo"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2},"responseId":"r1"}`,
	}}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newRespGeminiTestProxyLogs(t, srv.URL, store)

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, respGeminiPost(`{"model":"gpt-4o","input":"hi","stream":true}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	path, query, hdr, body := up.captured(t)
	require.Equal(t, "/v1beta/models/gpt-4o:streamGenerateContent", path)
	require.Equal(t, "alt=sse", query, "流式只用 alt=sse")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"))
	require.Empty(t, hdr.Get("Authorization"))
	require.False(t, gjson.GetBytes(body, "model").Exists(), "出网体不得含 model：%s", body)
	require.False(t, gjson.GetBytes(body, "stream").Exists(), "出网体不得含 stream：%s", body)

	out := rec.Body.String()
	require.Contains(t, out, "event: response.created")
	require.Contains(t, out, `"delta":"he"`)
	require.Contains(t, out, `"delta":"llo"`)
	require.Contains(t, out, "event: response.completed")
	require.Equal(t, 1, strings.Count(out, "event: response.completed"), "终态必须恰好一次：%s", out)
	require.Contains(t, out, `"output_tokens":6`, "终态 usage 含 thoughts")
	require.NotContains(t, out, "thoughtsTokenCount",
		"流式面同样不得把 gemini 的 usage 键名漏给 resp 客户端")
	require.NotContains(t, out, "data: [DONE]", "resp 客户端面没有 [DONE]（那是 chat 的终态）")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(10), store.logs[0].InputTokens)
	require.Equal(t, int64(6), store.logs[0].OutputTokens)
}

// TestRespToGeminiBlockedBillsZero A11 的 0 计费格：`promptFeedback.blockReason` 且
// 0 候选 ⇒ 客户端拿到 status=incomplete/content_filter 的空响应，落账为 0。
func TestRespToGeminiBlockedBillsZero(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(`{"promptFeedback":{"blockReason":"SAFETY"},
		"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9},"responseId":"r1"}`)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newRespGeminiTestProxyLogs(t, srv.URL, store)

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, respGeminiPost(respGeminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "incomplete", gjson.GetBytes(rec.Body.Bytes(), "status").String())
	require.Equal(t, "content_filter", gjson.GetBytes(rec.Body.Bytes(), "incomplete_details.reason").String())
	require.Equal(t, int64(0), gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int(),
		"拦截响应在客户端面归零")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Zero(t, store.logs[0].InputTokens, "拦截响应不计输入")
	require.Zero(t, store.logs[0].OutputTokens)
}

// TestRespToGeminiUpstreamErrorPassthrough 上游 4xx + gemini 错误信封 ⇒ 客户端拿到
// 4xx（既有中继口径，不是成功响应），不落账。
//
// 本用例自带桩（`geminiNativeUpstream` 恒回 200，而 gemini 的错误信封只随非 2xx
// 到达）——不能在共享 helper 上加开关，那是别的方向的夹具。
func TestRespToGeminiUpstreamErrorPassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"bad key AIza-SECRET","status":"INVALID_ARGUMENT"}}`))
	}))
	defer srv.Close()
	p := newRespGeminiTestProxy(t, srv.URL)

	rec := httptest.NewRecorder()
	p.HandleResponses(rec, respGeminiPost(respGeminiBody))
	// 上游 4xx 的既有口径是**原样中继**（`rule` 的分类保留上游语义；未识别错误才
	// 归一化成 502）——本方向不引入第二套错误翻译。
	require.Equal(t, http.StatusBadRequest, rec.Code, "上游 4xx 必须原样映射：%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "INVALID_ARGUMENT")
}

// TestRespToGeminiCustomTemplatePatchApplies A10 的**patch load-bearing**格（resp 面）：
// custom 模板的 `request_patch` 必须按 `gemini` 键生效，且**剥离仍在 bodyPatch 之后**
// （patch set 的 model/stream 同样不得出网）。
//
// 与 `TestChatToGeminiCustomTemplatePatchApplies` 同构，但注入点不同：本方向的
// 转换产物来自 resp 源（`contents`/`systemInstruction` 由 resp 的 input/instructions
// 生成），所以「patch 在转换之后」这件事也顺带被钉住（patch 能 set `custom_flag`，
// 而 `contents` 仍是 resp 源映射出来的）。
func TestRespToGeminiCustomTemplatePatchApplies(t *testing.T) {
	srv, cap := newPatchUpstream(t, http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},
		"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2},
		"modelVersion":"gemini-2.5-pro"}`)
	tpl := customPatchTpl(t, 1, srv.URL, []domain.RequestFormat{domain.FormatGemini}, `{
		"formats": {"gemini": {
			"headers": {"X-Patch-Fmt": "on"},
			"set": {"model": "patched-model", "stream": true, "custom_flag": "on"}
		}}
	}`)
	p := newPatchProxy(t, tpl, nil, []domain.ProtocolConvert{domain.ProtocolConvertRespToGemini}, nil, "", nil)

	rec := postViaRouter(p, "/v1/responses", map[string]string{"Authorization": "Bearer ck-1"},
		[]byte(`{"model":"gpt-4o","instructions":"be nice","input":"hi"}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got := cap.only(t)
	require.Equal(t, "/v1beta/models/gpt-4o:generateContent", got.Path)
	require.Equal(t, "on", got.Header.Get("X-Patch-Fmt"), "formats.gemini 层头 patch 生效（层键错则取不到）")
	require.Equal(t, "on", gjson.GetBytes(got.Body, "custom_flag").String(), "body set 生效: %s", got.Body)
	require.False(t, gjson.GetBytes(got.Body, "model").Exists(), "剥离在 patch 之后（patch 的 model 也不出网）: %s", got.Body)
	require.False(t, gjson.GetBytes(got.Body, "stream").Exists(), "同上（stream）: %s", got.Body)
	require.Equal(t, "hi", gjson.GetBytes(got.Body, "contents.0.parts.0.text").String(), "转换产物本体仍在")
	require.Equal(t, "be nice", gjson.GetBytes(got.Body, "systemInstruction.parts.0.text").String())
}
