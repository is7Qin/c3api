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
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// --- A15：`modelVersion` 回填客户端模型 ---
//
// 回填与 chat 的 `model` **同源**（spec §4.8）：只有模板开**隐式映射**
// （`ModelMappingModeImplicit`）时 `Selection.ClientResponseModel` 才返回客户端
// 模型名，改写层才动 `modelVersion`；透传模式的语义见
// `TestGeminiDirectionConfigured`（`modelVersion` = 上游回显值，与 chat 的
// `model` 一致）。

// newGeminiImplicitProxy 隐式映射模板（客户端模型 client-model → 上游
// upstream-model），组配置 gemini_to_chat。
func newGeminiImplicitProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	tpl := newImplicitTpl(upstream, domain.FormatOpenAIChat, domain.ModelMappingModeImplicit)
	accs := map[int64][]*domain.Account{10: {{
		ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, MaxConcurrency: 4,
	}}}
	return newConvertedTestProxyAccsLogs(t, accs,
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat}, noopLogStore{}, 30*time.Second)
}

// TestGeminiModelVersionRewrittenNonStream 非流式：`modelVersion` 是客户端模型，
// 上游模型名不出现在响应里。
func TestGeminiModelVersionRewrittenNonStream(t *testing.T) {
	up := &geminiUpstream{reply: []byte(`{"id":"c1","object":"chat.completion","model":"upstream-model",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)}
	srv := up.srv(t)
	p := newGeminiImplicitProxy(t, srv.URL)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:generateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, _, body := up.last(t)
	require.Equal(t, "upstream-model", gjson.GetBytes(body, "model").String(),
		"隐式映射：出站模型名是映射后的 upstream-model")

	out := rec.Body.Bytes()
	require.Equal(t, "client-model", gjson.GetBytes(out, "modelVersion").String(),
		"modelVersion 必须回填客户端模型（A15）")
	require.NotContains(t, string(out), "upstream-model", "上游模型名不得出现在响应里")
}

// TestGeminiModelVersionRewrittenArrayStream 数组模式的逐帧回填（`modelVersion`
// 出现在每个 mapper 产出的裸对象里 ⇒ 改写层必须逐帧生效）。
func TestGeminiModelVersionRewrittenArrayStream(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"upstream-model"}`,
		`{"choices":[{"delta":{},"finish_reason":"stop","index":0}],"id":"c1","model":"upstream-model"}`,
	}}
	srv := up.srv(t)
	p := newGeminiImplicitProxy(t, srv.URL)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	raw := rec.Body.String()
	require.True(t, json.Valid([]byte(raw)), raw)
	require.NotContains(t, raw, "upstream-model", "任何帧都不得泄漏上游模型名：%s", raw)
	require.Contains(t, raw, `"modelVersion":"client-model"`)

	var frames []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &frames))
	for i, f := range frames {
		require.Equal(t, "client-model", f["modelVersion"], "第 %d 帧的 modelVersion 必须已回填：%v", i, f)
	}
}

// TestGeminiModelVersionRewrittenSSEStream `?alt=sse` 同样逐帧回填（编码不同，
// 改写点同一个）。
func TestGeminiModelVersionRewrittenSSEStream(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"upstream-model"}`,
	}}
	srv := up.srv(t)
	p := newGeminiImplicitProxy(t, srv.URL)

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/client-model:streamGenerateContent?alt=sse", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	raw := rec.Body.String()
	require.NotContains(t, raw, "upstream-model")
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		require.Equal(t, "client-model", gjson.Get(payload, "modelVersion").String(), "帧未回填：%s", payload)
	}
}

// TestModelVersionPathTable `modelVersion` 与 `model` 同表（单一实现）：
// 两条改写路径都要命中。
func TestModelVersionPathTable(t *testing.T) {
	in := []byte(`{"model":"upstream-model","modelVersion":"upstream-model","candidates":[]}`)
	out := rewriteResponseModelJSON(in, "client-model")
	require.Equal(t, "client-model", gjson.GetBytes(out, "model").String())
	require.Equal(t, "client-model", gjson.GetBytes(out, "modelVersion").String())
	// 空模型名恒走空路径（既有语义不变）。
	require.Equal(t, in, rewriteResponseModelJSON(in, ""))

	// 预筛必须是裸键（`"model"` 带闭引号会漏 `"modelVersion"`）。
	require.True(t, strings.Contains(string(in), "model"))
	frames := rewriteConvertedFrames([]byte("data: "+string(in)+"\n\n"), "client-model")
	require.Contains(t, string(frames), `"modelVersion":"client-model"`,
		"converted_rewriter 的预筛必须能命中 modelVersion（A15 的流式路径）")
}
