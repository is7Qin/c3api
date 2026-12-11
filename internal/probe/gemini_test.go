// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// A11（spec chat-to-gemini §4.7）：gemini 上游可探测——工厂 + 准入 + 预览。

// geminiSpec 构造一个 gemini 上游探测规格（静态 key 族）。
func geminiSpec(baseURL, model string) domain.ProbeSpec {
	spec := staticSpec(baseURL)
	spec.Format = domain.FormatGemini
	spec.RequestedModel = model
	spec.UpstreamModel = model
	spec.Input = "hi"
	return spec
}

// geminiOK 是 gemini 的最小成功体（官方 GenerateContentResponse 形态）。
const geminiOK = `{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}`

// TestProbeGemini 路径模板 + 鉴权头 + body 形态 + 成功判定/预览。
//
// 四个断言各自对着一个真实的错法：
//  1. 路径走 ResolveUpstreamPath 会拼出 `/v1/`（空尾段）——所以钉官方完整路径；
//  2. `?key=` 会把密钥写进 URL——所以钉 query 为空且头里是 x-goog-api-key；
//  3. 模型名必须**只**在路径里（body 里再写一遍是 chat 的形态，不是 gemini）；
//  4. 预览必须来自 candidates[].content.parts[].text（否则成功判定永远失败）。
func TestProbeGemini(t *testing.T) {
	got := captureChan()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- capturedReq{
			method:   r.Method,
			path:     r.URL.Path,
			rawQuery: r.URL.RawQuery,
			host:     r.Host,
			auth:     r.Header.Get("Authorization"),
			apiKey:   r.Header.Get("X-Goog-Api-Key"),
			body:     body,
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiOK))
	}))
	defer up.Close()

	p := newTestProber(t, nil)
	res := p.Probe(context.Background(), geminiSpec(up.URL, "gemini-2.5-pro"))
	require.True(t, res.Success, "error=%s detail=%s", res.Error, res.Detail)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, domain.FormatGemini, res.Format)
	require.Equal(t, "hi", res.OutputPreview, "预览必须来自 candidates[].content.parts[].text")
	require.Empty(t, res.Error)

	c := <-got
	require.Equal(t, http.MethodPost, c.method)
	require.Equal(t, "/v1beta/models/gemini-2.5-pro:generateContent", c.path,
		"必须走 ExpandUpstreamPath 的模板展开（ResolveUpstreamPath 会拼出 /v1/ + 空尾段）")
	require.Empty(t, c.rawQuery, "探测固定非流式：不得追加 alt=sse，也不得带 ?key=")
	require.Equal(t, "sk-test", c.apiKey, "凭据只走 x-goog-api-key 头")
	require.Empty(t, c.auth, "不得同时发 Authorization（gemini 上游不认识，且是同一密钥的第二处落点）")
	require.Equal(t, "hi", gjson.GetBytes(c.body, "contents.0.parts.0.text").String())
	require.Equal(t, "user", gjson.GetBytes(c.body, "contents.0.role").String())
	require.Equal(t, int64(domain.ProbeDefaultOutputTokens), gjson.GetBytes(c.body, "generationConfig.maxOutputTokens").Int())
	require.False(t, gjson.GetBytes(c.body, "model").Exists(), "模型名只在路径里（gemini 请求体没有 model 字段）")
	require.False(t, gjson.GetBytes(c.body, "stream").Exists(), "gemini 的 stream 是 URL 动作，不是 body 字段")
}

// TestProbeGeminiCustomPathOverride custom 模板的第 8 键覆盖路径模板：展开器是
// 唯一实现（`{model}`/`{action}` 由 domain 展开），探测侧不复制第二套拼接。
func TestProbeGeminiCustomPathOverride(t *testing.T) {
	paths := captureChan()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- capturedReq{method: r.Method, path: r.URL.Path, apiKey: r.Header.Get("X-Goog-Api-Key")}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiOK))
	}))
	defer up.Close()

	spec := geminiSpec(up.URL, "gemini-2.5-pro")
	spec.CredentialType = "custom"
	spec.Upstream = domain.NewTemplateUpstream(map[string]string{
		"gemini": "proxy/google/models/{model}:{action}",
	}, nil)

	p := newTestProber(t, nil)
	res := p.Probe(context.Background(), spec)
	require.True(t, res.Success, "error=%s detail=%s", res.Error, res.Detail)

	c := <-paths
	require.Equal(t, "/proxy/google/models/gemini-2.5-pro:generateContent", c.path)
	require.Equal(t, "sk-test", c.apiKey)
}

// TestProbeGeminiRequestPatchFormatLayer 第 8 键在 request_patch 的**格式层**生效：
// 格式键 = "gemini"（键集合与数据面同源），`{api_key}` 在头里展开成当次裸 key。
func TestProbeGeminiRequestPatchFormatLayer(t *testing.T) {
	got := captureChan()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- capturedReq{method: r.Method, path: r.URL.Path, apiKey: r.Header.Get("X-Goog-Api-Key")}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(geminiOK))
	}))
	defer up.Close()

	spec := geminiSpec(up.URL, "gemini-2.5-pro")
	spec.CredentialType = "custom"
	spec.Upstream = domain.NewTemplateUpstream(nil, &domain.RequestPatch{
		Formats: map[domain.UpstreamPathKey]domain.FormatPatch{
			domain.UpstreamPathGemini: {Headers: map[string]string{"X-Goog-Api-Key": "{api_key}"}},
		},
	})

	p := newTestProber(t, nil)
	res := p.Probe(context.Background(), spec)
	require.True(t, res.Success, "error=%s detail=%s", res.Error, res.Detail)

	c := <-got
	require.Equal(t, "sk-test", c.apiKey, "格式层头的 {api_key} 必须展开成当次裸 key")
}

// TestProbeGeminiNoUsableOutput 200 但没有 candidates（只有 promptFeedback）⇒
// 无可用输出（不是成功，也不是「请求失败」）。
func TestProbeGeminiNoUsableOutput(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":3}}`))
	}))
	defer up.Close()

	p := newTestProber(t, nil)
	res := p.Probe(context.Background(), geminiSpec(up.URL, "gemini-2.5-pro"))
	require.False(t, res.Success)
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.Empty(t, res.OutputPreview)
}

// TestProbeGeminiThoughtPartSkipped 只含思考段（`thought:true`）⇒ 不可判定：
// 思考不是可展示输出（与客户端转换侧的判据同源）。
func TestProbeGeminiThoughtPartSkipped(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"thinking","thought":true}]}}]}`))
	}))
	defer up.Close()

	p := newTestProber(t, nil)
	res := p.Probe(context.Background(), geminiSpec(up.URL, "gemini-2.5-pro"))
	require.False(t, res.Success)
	require.Equal(t, domain.ProbeErrorNoUsableOutput, res.Error)
	require.Empty(t, res.OutputPreview)
}

// TestProbeGeminiFunctionCallFeedsPreview 纯工具调用也是有效结论（`name(args)`）。
func TestProbeGeminiFunctionCallFeedsPreview(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"answer","args":{"answer":21}}}]},"finishReason":"STOP"}]}`))
	}))
	defer up.Close()

	p := newTestProber(t, nil)
	res := p.Probe(context.Background(), geminiSpec(up.URL, "gemini-2.5-pro"))
	require.True(t, res.Success, "error=%s", res.Error)
	require.Contains(t, res.OutputPreview, "answer")
	require.Contains(t, res.OutputPreview, "21")
}
