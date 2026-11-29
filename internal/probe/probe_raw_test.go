// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// TestProbeWithRawChatBodyIsExact chat 200 回执：原文逐字等于上游字节。
func TestProbeWithRawChatBodyIsExact(t *testing.T) {
	const upstream = `{"id":"x","choices":[{"message":{"content":"hello 世界"}}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstream))
	}))
	defer up.Close()

	res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), staticSpec(up.URL))
	require.True(t, res.Success)
	require.Equal(t, upstream, string(raw.Bytes), "原文必须逐字等于上游字节（未投影/未脱敏）")
	require.Equal(t, domain.ProbeRawEncodingUTF8, raw.Encoding)
	require.Equal(t, "application/json", raw.ContentType)
	require.False(t, raw.Truncated, "未超上限时 body 截断位不得置位")
	// 结论侧仍是白名单对象：preview 只带抽取后的模型可见文本，原始 envelope
	// （choices/id 等结构体文本）不得出现在那里。
	require.Equal(t, "hello 世界", res.OutputPreview, "preview 只含抽取后的模型可见文本")
	require.NotContains(t, res.OutputPreview, "choices", "原始 JSON envelope 不得进 ProbeResult")
}

// TestProbeWithRawMatchesProbe ProbeWithRaw 与 Probe 的结论完全一致（零重复实现）：
// 同一上游、同一 spec，两条入口的 ProbeResult 必须逐字段相等。
func TestProbeWithRawMatchesProbe(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"same"}}]}`))
	}))
	defer up.Close()

	p := newTestProber(t, nil)
	spec := staticSpec(up.URL)
	plain := p.Probe(context.Background(), spec)
	res, raw := p.ProbeWithRaw(context.Background(), spec)
	// 延迟是唯一允许漂移的字段（两次真实调用）。
	res.LatencyMS, plain.LatencyMS = 0, 0
	require.Equal(t, plain, res, "Probe 必须就是丢弃 raw 的 ProbeWithRaw")
	require.NotEmpty(t, raw.Bytes)
}

// TestProbeWithRawNon200StillHasBody 上游 429 + body：ok/状态由结论侧表达，
// 原文仍必须带出（错误 envelope 也是排障原文）。
func TestProbeWithRawNon200StillHasBody(t *testing.T) {
	const upstream = `{"error":{"type":"rate_limit_exceeded","code":"rate_limit_exceeded"}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(upstream))
	}))
	defer up.Close()

	res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), staticSpec(up.URL))
	require.Equal(t, http.StatusTooManyRequests, res.StatusCode, "真实状态必须保留")
	require.False(t, res.Success)
	require.Equal(t, upstream, string(raw.Bytes), "非 200 的错误体同样是原文")
	require.Equal(t, domain.ProbeRawEncodingUTF8, raw.Encoding)
}

// TestProbeWithRawTransportFailureHasNoBody 传输层失败（拨号失败）⇒ 没有响应就
// 没有原文：raw 必须零值，结论落固定分类文案。
func TestProbeWithRawTransportFailureHasNoBody(t *testing.T) {
	// 关掉的服务端 ⇒ 连接被拒。
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	up.Close()

	res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), staticSpec(up.URL))
	require.Zero(t, res.StatusCode, "传输失败 status 必须为 0")
	require.False(t, res.Success)
	require.NotEmpty(t, res.Error)
	require.Empty(t, raw.Bytes, "没有响应就没有原文")
	require.Empty(t, raw.Encoding)
	require.False(t, raw.Truncated)
}

// TestProbeWithRawImageEncodingBase64 images 族：原文按 base64 标记（二进制可能
// 不是合法 UTF-8），内容仍是上游字节原样。
func TestProbeWithRawImageEncodingBase64(t *testing.T) {
	const upstream = `{"data":[{"b64_json":"aGVsbG8="}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(upstream))
	}))
	defer up.Close()

	// contentImageSpec 的 base_url 是占位；换成真实上游地址。
	spec := contentImageSpec(domain.ProbeImageModeGenerations, "")
	spec.BaseURL = up.URL
	res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), spec)
	require.True(t, res.Success, res.Error)
	require.Equal(t, domain.ProbeRawEncodingBase64, raw.Encoding, "图片族原文必须标记 base64（不是 UTF-8 文本）")
	require.Equal(t, upstream, string(raw.Bytes), "标记归标记，内容仍是上游字节原样（编码在呈现层做）")
}

// TestProbeWithRawCodexSSEIsToTerminal codex 族：原文是「到终态事件为止的 SSE
// 文本」，必须含 event: 行、以终态为界，且**不是**完整连接字节流。
func TestProbeWithRawCodexSSEIsToTerminal(t *testing.T) {
	const terminal = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\"}]}}\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, ok := w.(http.Flusher)
		// 终态之后仍继续写：扫描器必须在终态处停止读入，后面的字节不得出现。
		// 必须 flush 成**独立的 TCP 段/HTTP 块**：如果和终态挤在同一次 Read 里，
		// 扫描器已经把它读进缓冲，后半段就对「是否越界」无判别力（实测 rest=0）。
		_, _ = w.Write([]byte(terminal))
		if ok {
			fl.Flush()
			// 留出窗口让客户端先读走终态块，后续字节才落在「终态之后」。
			time.Sleep(50 * time.Millisecond)
		}
		_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"delta\":\"SHOULD-NOT-APPEAR\"}\n\n"))
		if ok {
			fl.Flush()
		}
	}))
	defer up.Close()

	spec := staticSpec("")
	spec.CredentialType = credential.TypeCodexPAT
	spec.Format = domain.FormatOpenAIResponses
	spec.Credential = "pat-test"
	res, raw := newTestProber(t, &rewriteTransport{target: up.URL}).ProbeWithRaw(context.Background(), spec)
	require.True(t, res.Success, res.Error)
	require.Equal(t, domain.ProbeRawEncodingUTF8, raw.Encoding)
	body := string(raw.Bytes)
	require.Contains(t, body, "event: response.completed", "codex 原文是 SSE 文本（含 event: 行）")
	require.NotContains(t, body, "SHOULD-NOT-APPEAR",
		"原文只到终态事件为止：终态之后的字节不是「原文」的一部分（不做 drain）")
}

// TestProbeNilProberWithRawDoesNotPanic nil 接收者同样不许 panic（与 Probe 一致）。
func TestProbeNilProberWithRawDoesNotPanic(t *testing.T) {
	var p *Prober
	require.NotPanics(t, func() {
		res, raw := p.ProbeWithRaw(context.Background(), staticSpec("https://upstream.example"))
		require.False(t, res.Success)
		require.NotEmpty(t, res.Error)
		require.Empty(t, raw.Bytes)
	})
}

// TestProbeWithRawBodyTooLargeHasNoTruncatedBody 超过 2 MiB：结论走固定文案
// `response exceeds 2 MiB`，body 为空——没有「截断的前缀」被当成原文回执。
//
// 语义澄清：本实现**不保留**超限前缀（readLimitedBody 在溢出时直接丢弃 body），
// 因此 response.truncated 恒 false 而 error 非空；契约保留 truncated 字段是为
// 了给「截断」一个不与 64 KiB preview 位混淆的落点。
func TestProbeWithRawBodyTooLargeHasNoTruncatedBody(t *testing.T) {
	big := strings.Repeat("a", domain.ProbeMaxBodyBytes+1024)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, big)
	}))
	defer up.Close()

	res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), staticSpec(up.URL))
	require.Equal(t, domain.ProbeErrorBodyTooLarge, res.Error)
	require.Empty(t, raw.Bytes, "溢出上限时不得回执截断前缀（它不是完整原文）")
	require.False(t, raw.Truncated, "truncated 是 body 上限位；本实现溢出即走 error，不置位")
}
