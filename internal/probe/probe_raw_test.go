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
	"unicode/utf8"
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

// TestProbeWithRawEncodingByContent 原文的 encoding 按「声明优先、字节兜底」判定
// （spec probe-decl-classify §3 D5）：Content-Encoding/Content-Type 的声明先说
// 话，缺省时由字节（utf8.Valid + 无二进制控制字节）决定——与它来自哪个端点无关
// （网关错误页、误配上游都可能）。
//
// 为什么这是判据而不是细节：回执承诺「逐字」。非 UTF-8 字节进 Go string 再
// JSON 编码会被替换成 U+FFFD，原文不可逆地毁掉。所以只要字节不是合法 UTF-8
// 或含裸 C0 控制字节，就必须用 base64 承载。
func TestProbeWithRawEncodingByContent(t *testing.T) {
	t.Run("合法 UTF-8 JSON ⇒ utf8", func(t *testing.T) {
		const upstream = `{"data":[{"b64_json":"aGVsbG8="}]}`
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(upstream))
		}))
		defer up.Close()

		spec := contentImageSpec(domain.ProbeImageModeGenerations, "")
		spec.BaseURL = up.URL
		res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), spec)
		require.True(t, res.Success, res.Error)
		require.Equal(t, domain.ProbeRawEncodingUTF8, raw.Encoding, "合法 UTF-8 必须按 utf8 回执（不需要 base64 膨胀）")
		require.Equal(t, upstream, string(raw.Bytes), "内容永远是上游字节原样")
	})

	t.Run("非 UTF-8 二进制 ⇒ base64", func(t *testing.T) {
		bin := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0xff, 0xfe, 0x00}
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bin)
		}))
		defer up.Close()

		spec := contentImageSpec(domain.ProbeImageModeGenerations, "")
		spec.BaseURL = up.URL
		_, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), spec)
		require.Equal(t, domain.ProbeRawEncodingBase64, raw.Encoding, "非 UTF-8 字节必须 base64，否则原文被 U+FFFD 毁掉")
		require.Equal(t, bin, raw.Bytes, "字节必须逐字保留")
	})

	t.Run("合法 UTF-8 的二进制 MIME ⇒ 仍 base64", func(t *testing.T) {
		// 这是黑名单方案的漏点：tar/压缩包这类"主要是 ASCII 和 NUL"的二进制，
		// 字节完全可能是合法 UTF-8。按字节判就会误判成文本，控制字符破坏 JSON。
		asciiBinary := []byte("0000644\x0000000\x0000000\x00000000000")
		require.True(t, utf8.Valid(asciiBinary), "fixture 必须本身是合法 UTF-8（否则测不到这个漏点）")
		for _, ct := range []string{
			"application/x-gzip", "application/x-tar", "application/x-7z-compressed",
			"application/x-rar-compressed", "application/octet-stream", "image/png",
		} {
			require.Equal(t, domain.ProbeRawEncodingBase64, rawEncodingFor(asciiBinary, ct, ""),
				"%s 是二进制类，字节碰巧是合法 UTF-8 也必须 base64（文本白名单之外一律二进制）", ct)
		}
	})

	t.Run("没有 Content-Type ⇒ 声明缺省，按字节判定", func(t *testing.T) {
		// 缺省 = 「没有声明」，不是「二进制证据」：SSE/JSON 端点常常根本不回
		// Content-Type，一律标 base64 会让规则面板把合法文本当二进制。
		require.Equal(t, domain.ProbeRawEncodingUTF8, rawEncodingFor([]byte("plain ascii"), "", ""),
			"无 Content-Type 且字节合法 ⇒ utf8")
		require.Equal(t, domain.ProbeRawEncodingUTF8, rawEncodingFor([]byte("plain ascii"), "   ", ""),
			"空白 Content-Type 等同于没有声明")
		// 最后闸门仍然是字节：合法 UTF-8 里的裸 C0 与非法 UTF-8 都进 base64。
		require.Equal(t, domain.ProbeRawEncodingBase64, rawEncodingFor([]byte("tar\x000644"), "", ""),
			"含 NUL 的合法 UTF-8 仍是二进制")
		require.Equal(t, domain.ProbeRawEncodingBase64, rawEncodingFor([]byte{0xff, 0xfe}, "", ""),
			"非法 UTF-8 一律 base64")
	})

	t.Run("yaml 属文本族", func(t *testing.T) {
		for _, ct := range []string{"application/yaml", "application/x-yaml", "text/yaml"} {
			require.Equal(t, domain.ProbeRawEncodingUTF8, rawEncodingFor([]byte("a: 1"), ct, ""), "%s 是文本格式", ct)
		}
	})

	t.Run("文本类声明 + 合法字节 ⇒ utf8", func(t *testing.T) {
		for _, ct := range []string{"text/plain", "application/json", "text/event-stream", "application/xml"} {
			require.Equal(t, domain.ProbeRawEncodingUTF8, rawEncodingFor([]byte("hello"), ct, ""), "%s 属文本族", ct)
		}
	})

	t.Run("文本类声明但字节非法 ⇒ base64", func(t *testing.T) {
		require.Equal(t, domain.ProbeRawEncodingBase64, rawEncodingFor([]byte{0xff, 0xfe}, "application/json", ""),
			"声明是文本也要看字节：上游可能在文本端点回错东西")
	})

	// Content-Encoding 的判据在 rawEncodingFor 里，直接对它断言比构造一条
	// 「真的返回压缩帧」的上游更稳：Go 的 http.Transport 默认会自动解压 gzip，
	// 端到端造这条路径需要关掉透明解压，测的东西就跑到别处去了。
	t.Run("Content-Encoding 非 identity ⇒ base64（body 是压缩字节）", func(t *testing.T) {
		require.Equal(t, domain.ProbeRawEncodingBase64, rawEncodingFor([]byte("plain ascii"), "application/json", "gzip"),
			"声明压缩时 body 是压缩字节，即便碰巧是合法 UTF-8 也不能当文本")
		require.Equal(t, domain.ProbeRawEncodingUTF8, rawEncodingFor([]byte("plain ascii"), "application/json", ""),
			"没有 Content-Encoding 时按字节判定")
		require.Equal(t, domain.ProbeRawEncodingUTF8, rawEncodingFor([]byte("plain ascii"), "application/json", "identity"),
			"identity 等于不压缩")
	})

	t.Run("声明 image/* 但字节碰巧是合法 UTF-8 ⇒ 仍 base64", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("plain ascii"))
		}))
		defer up.Close()

		spec := contentImageSpec(domain.ProbeImageModeGenerations, "")
		spec.BaseURL = up.URL
		_, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), spec)
		require.Equal(t, domain.ProbeRawEncodingBase64, raw.Encoding, "Content-Type 明确是二进制类时必须 base64")
	})
}

// TestProbeWithRawCodexUsesResponseHeaders codex 族的原文也必须按**真实响应头**
// 判定 encoding，不能因为「它总是 SSE 文本」就把 header 丢掉。
//
// 为什么这条单独存在：codex 走 StreamBodyOnce 这个 seam，响应头不在 probe 包
// 手里。上一版把它写成 rawBody(scan.body, "", "")——参数位是空的，于是
// Content-Encoding/Content-Type 判据对 codex 整条失效。
// Content-Type 透传是最低可观测证据：拿不到它，说明 seam 的 header 根本没接出来。
//
// 注：不在这里伪造 Content-Encoding: gzip——Go 的 Transport 会透明解压，造出来
// 的响应体已经不是压缩字节，测的东西跑到别处去了。压缩判定由
// TestProbeWithRawEncodingByContent 直接对 rawEncodingFor 钉住。
func TestProbeWithRawCodexUsesResponseHeaders(t *testing.T) {
	const terminal = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\"}]}}\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(terminal))
	}))
	defer up.Close()

	spec := staticSpec("")
	spec.CredentialType = credential.TypeCodexPAT
	spec.Format = domain.FormatOpenAIResponses
	spec.Credential = "pat-test"
	_, raw := newTestProber(t, &rewriteTransport{target: up.URL}).ProbeWithRaw(context.Background(), spec)
	require.Equal(t, "text/event-stream", raw.ContentType,
		"codex 原文必须透传真实 Content-Type——拿不到它说明 seam 的 header 没接出来")
	require.Equal(t, domain.ProbeRawEncodingUTF8, raw.Encoding, "SSE 文本按 utf8")
	require.NotEmpty(t, raw.Bytes)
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

// TestProbeWithRawBodyTooLargeKeepsPrefixAndFlagsTruncated 超过 2 MiB：结论走
// 固定文案 `response exceeds 2 MiB`，但回执**仍给出读到的前缀**并置 truncated。
//
// 为什么不能只回空 body：排障时「前面这些是好的、后面被截掉了」与「什么都没拿到」
// 是两个完全不同的诊断结论。截断前缀加上 error 文案足以定位问题，而空 body 只剩
// 一个错误码。
//
// truncated 是 body 上限位（2/8 MiB），与 ProbeResult.PreviewTruncated（64 KiB）
// 是两个不同的位。
func TestProbeWithRawBodyTooLargeKeepsPrefixAndFlagsTruncated(t *testing.T) {
	big := strings.Repeat("a", domain.ProbeMaxBodyBytes+1024)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, big)
	}))
	defer up.Close()

	res, raw := newTestProber(t, nil).ProbeWithRaw(context.Background(), staticSpec(up.URL))
	require.Equal(t, domain.ProbeErrorBodyTooLarge, res.Error)
	require.NotEmpty(t, raw.Bytes, "超限也必须回执读到的前缀——「拿到一部分」与「什么都没拿到」是不同的诊断结论")
	require.LessOrEqual(t, len(raw.Bytes), domain.ProbeMaxBodyBytes, "前缀不得超过上限")
	require.True(t, raw.Truncated, "body 确实被上限截断，必须置位")
}
