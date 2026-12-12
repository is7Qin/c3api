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

// mess → gemini 上游（spec resp-mess-to-gemini §4.6.2 / T3-2）的接线级用例。分工同
// `resp_gemini_test.go`：映射语义在 internal/protoconv，这里只判 wire 面、客户端
// 形态与落账。
//
// 上游流末的终态补发**不再有代理侧真值表**（`needsTerminal` 已删，spec
// backlog-behavior-fixes S1）：转换车道恒装 `sserelay.Config.Terminal`，"某方向有没有
// 终态"只由 `protoconv.StreamMapper.FinishOnce()` 回答（判宽会双发终态、客户端 SDK
// 直接报错，判窄会让客户端永远等不到 `message_stop`——后半句现在由 protoconv 的
// `finish_once_test.go` 与 proxy 的 `converted_terminal_install_test.go` 共同钉住）。

// newMessGeminiTestProxyLogs 模板支持 gemini（上游），组级方向 = mess_to_gemini。
func newMessGeminiTestProxyLogs(t *testing.T, upstream string, store *captureLogStore) *Proxy {
	t.Helper()
	return newConvertedTestProxyLogs(t, upstream, []domain.RequestFormat{domain.FormatGemini},
		[]domain.ProtocolConvert{domain.ProtocolConvertMessToGemini}, store, 30*time.Second)
}

// messGeminiBody 最小 mess 客户端请求。
const messGeminiBody = `{"model":"claude-sonnet-4-5","max_tokens":64,"system":"be nice",
	"messages":[{"role":"user","content":"hi"}]}`

// messGeminiPost 构造打到 /v1/messages 的客户端请求。
func messGeminiPost(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	return req
}

// TestMessToGeminiNonStreamTransport A10：出站 wire 面 + mess 响应形状（`msg_` id、
// `stop_reason`、usage 净额）+ A11 落账。
func TestMessToGeminiNonStreamTransport(t *testing.T) {
	// 同 resp 面：fixture 必须带缓存分量，否则 gross == net，落账面断言写成 gross
	// 也会全绿（P7 评审 Minor）。
	up := &geminiNativeUpstream{reply: []byte(`{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"cachedContentTokenCount":3,"totalTokenCount":16},"modelVersion":"gemini-2.5-pro","responseId":"r1"}`)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newMessGeminiTestProxyLogs(t, srv.URL, store)

	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, messGeminiPost(messGeminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	path, query, hdr, body := up.captured(t)
	require.Equal(t, "/v1beta/models/claude-sonnet-4-5:generateContent", path)
	require.Empty(t, query, "非流式不得带 alt=sse")
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"))
	require.Empty(t, hdr.Get("Authorization"), "不得同时发 Authorization")
	require.False(t, gjson.GetBytes(body, "model").Exists(), "出网体不得含 model：%s", body)
	require.False(t, gjson.GetBytes(body, "stream").Exists(), "出网体不得含 stream：%s", body)
	require.Equal(t, "hi", gjson.GetBytes(body, "contents.0.parts.0.text").String())
	require.Equal(t, "be nice", gjson.GetBytes(body, "systemInstruction.parts.0.text").String())
	require.Equal(t, int64(64), gjson.GetBytes(body, "generationConfig.maxOutputTokens").Int())

	out := rec.Body.Bytes()
	require.Equal(t, "message", gjson.GetBytes(out, "type").String())
	require.Equal(t, "assistant", gjson.GetBytes(out, "role").String())
	require.True(t, strings.HasPrefix(gjson.GetBytes(out, "id").String(), "msg_"), "mess 响应的 id：%s", out)
	require.Equal(t, "end_turn", gjson.GetBytes(out, "stop_reason").String())
	require.Equal(t, "hi", gjson.GetBytes(out, "content.0.text").String())
	require.Equal(t, int64(7), gjson.GetBytes(out, "usage.input_tokens").Int(),
		"mess 面 input 是 **net**（10 gross − 3 cache_read；Anthropic 契约把缓存单列）")
	require.Equal(t, int64(3), gjson.GetBytes(out, "usage.cache_read_input_tokens").Int(),
		"缓存分量单列在 cache_read_input_tokens")
	require.Equal(t, int64(6), gjson.GetBytes(out, "usage.output_tokens").Int(), "输出含 thoughts")
	require.NotContains(t, rec.Body.String(), "thoughtsTokenCount",
		"gemini 的 usage 键名不得漏给 mess 客户端（thoughts 已并入 output_tokens）")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(7), store.logs[0].InputTokens, "落账面是 net（10 gross − 3 cache_read）")
	require.Equal(t, int64(6), store.logs[0].OutputTokens)
	// total 是**派生量**（`buildLog`：gross 输入 + 输出 = 10 + 6），不提取上游
	// `totalTokenCount`（spec 2026-12-07-stats-cache-accounting §2）⇒ 有缓存命中时
	// `total != input + output` 是**设计如此**（input 是 net、total 按 gross 算）。
	require.Equal(t, int64(16), store.logs[0].TotalTokens, "total = gross 10 + 输出 6（不是 net 7 + 6）")
}

// TestMessToGeminiStreamTransport A10：`alt=sse` 只在流式出现、出站体剥离
// model/stream、客户端拿到 message_start…message_stop 且终态恰好一次。
func TestMessToGeminiStreamTransport(t *testing.T) {
	up := &geminiNativeUpstream{frames: []string{
		`{"candidates":[{"content":{"parts":[{"text":"he"}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-pro","responseId":"r1"}`,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f","args":{"a":1}}}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2},"responseId":"r1"}`,
	}}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newMessGeminiTestProxyLogs(t, srv.URL, store)

	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, messGeminiPost(`{"model":"claude-sonnet-4-5","max_tokens":64,
		"messages":[{"role":"user","content":"hi"}],"stream":true}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	path, query, hdr, body := up.captured(t)
	require.Equal(t, "/v1beta/models/claude-sonnet-4-5:streamGenerateContent", path)
	require.Equal(t, "alt=sse", query)
	require.Equal(t, "sk-upstream", hdr.Get("X-Goog-Api-Key"))
	require.False(t, gjson.GetBytes(body, "model").Exists(), "出网体不得含 model：%s", body)
	require.False(t, gjson.GetBytes(body, "stream").Exists(), "出站体不得含 stream：%s", body)

	out := rec.Body.String()
	require.Contains(t, out, "event: message_start")
	require.Contains(t, out, `"text_delta"`)
	require.Contains(t, out, "event: message_delta")
	require.Equal(t, 1, strings.Count(out, "event: message_stop"), "终态必须恰好一次：%s", out)
	require.Contains(t, out, `"input_tokens":10`, "终态 usage net（无缓存 ⇒ gross）")
	require.Contains(t, out, `"output_tokens":6`, "输出含 thoughts")
	require.NotContains(t, out, "thoughtsTokenCount",
		"流式面同样不得把 gemini 的 usage 键名漏给 mess 客户端")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Equal(t, int64(10), store.logs[0].InputTokens)
	require.Equal(t, int64(6), store.logs[0].OutputTokens)
}

// TestMessToGeminiBlockedBillsZero A11 的 0 计费格：`promptFeedback.blockReason` 且
// 0 候选 ⇒ `stop_reason=refusal` 的空消息，落账为 0。
func TestMessToGeminiBlockedBillsZero(t *testing.T) {
	up := &geminiNativeUpstream{reply: []byte(`{"promptFeedback":{"blockReason":"SAFETY"},
		"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":0,"totalTokenCount":9},"responseId":"r1"}`)}
	srv := up.srv(t)
	defer srv.Close()
	store := &captureLogStore{}
	p := newMessGeminiTestProxyLogs(t, srv.URL, store)

	rec := httptest.NewRecorder()
	p.HandleAnthropic(rec, messGeminiPost(messGeminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "refusal", gjson.GetBytes(rec.Body.Bytes(), "stop_reason").String())
	require.Equal(t, int64(0), gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens").Int())

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	require.Zero(t, store.logs[0].InputTokens, "拦截响应不计输入")
	require.Zero(t, store.logs[0].OutputTokens)
}

// 关于「流末要不要补终态」：**安装规则表已删除**（spec backlog-behavior-fixes S1）。
// 转换车道恒装 `sserelay.Config.Terminal`，「某方向有没有终态」只由
// `protoconv.StreamMapper.FinishOnce()` 的返回值回答（十二方向的产/不产真值表在
// `internal/protoconv/finish_once_test.go` 的 `TestFinishOnceTwelveDirections`），
// 干净 EOF 的三条新行为端到端钉在 `converted_terminal_install_test.go`。

// TestMessToGeminiCustomTemplatePatchApplies A10 的 patch load-bearing 格（mess 面），
// 同构于 `TestRespToGeminiCustomTemplatePatchApplies`。
func TestMessToGeminiCustomTemplatePatchApplies(t *testing.T) {
	srv, cap := newPatchUpstream(t, http.StatusOK, `{"candidates":[{"content":{"parts":[{"text":"hi"}]},
		"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2},
		"modelVersion":"gemini-2.5-pro"}`)
	tpl := customPatchTpl(t, 1, srv.URL, []domain.RequestFormat{domain.FormatGemini}, `{
		"formats": {"gemini": {
			"headers": {"X-Patch-Fmt": "on"},
			"set": {"model": "patched-model", "stream": true, "custom_flag": "on"}
		}}
	}`)
	p := newPatchProxy(t, tpl, nil, []domain.ProtocolConvert{domain.ProtocolConvertMessToGemini}, nil, "", nil)

	rec := postViaRouter(p, "/v1/messages", map[string]string{"Authorization": "Bearer ck-1"},
		// 模板只声明 gemini 格式，`Models` 由 `customPatchTpl` 固定为 gpt-4o 家族
		// ⇒ 客户端模型必须落在它里面（否则选号阶段 404，测的就不是 patch 了）。
		[]byte(`{"model":"gpt-4o","max_tokens":64,"system":"be nice","messages":[{"role":"user","content":"hi"}]}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got := cap.only(t)
	require.Equal(t, "/v1beta/models/gpt-4o:generateContent", got.Path)
	require.Equal(t, "on", got.Header.Get("X-Patch-Fmt"), "formats.gemini 层头 patch 生效")
	require.Equal(t, "on", gjson.GetBytes(got.Body, "custom_flag").String(), "body set 生效: %s", got.Body)
	require.False(t, gjson.GetBytes(got.Body, "model").Exists(), "剥离在 patch 之后: %s", got.Body)
	require.False(t, gjson.GetBytes(got.Body, "stream").Exists(), "同上（stream）: %s", got.Body)
	require.Equal(t, "hi", gjson.GetBytes(got.Body, "contents.0.parts.0.text").String())
	require.Equal(t, "be nice", gjson.GetBytes(got.Body, "systemInstruction.parts.0.text").String())
	require.Equal(t, int64(64), gjson.GetBytes(got.Body, "generationConfig.maxOutputTokens").Int())
}
