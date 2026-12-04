// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

// 本文件钉住「探测面：正文级声明分类」的端到端事实（spec probe-decl-classify
// §4 B 表与 §3 D8 的结构护栏）。
//
// 夹具纪律：用**包内合成 transport**（contentResponseBytes / contentRT），不开
// httptest——`net/http` 会给 SSE 自动嗅探 Content-Type: text/plain，且未知
// RoundTripper 不派生 DisableCompression，gzip 夹具会被透明解压。
//
// B16（BPS 既有 11 行逐行不变）不在这里重复断言：那是
// `internal/sdkbridge/bps_probe_test.go` 的既有表格，本单不改 sdkbridge 一行，
// 由 `go test ./internal/sdkbridge/` 保持绿来证明。

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// ---- 夹具 ----

const (
	// overloadSampleCode/Message 是生产样例里的原字节（spec §1）。
	overloadSampleMessage = "Our servers are currently overloaded. Please try again later."
	overloadSampleData    = `{"type":"error","sequence_number":3,"error":{"message":"` +
		overloadSampleMessage + `","type":"service_unavailable_error","param":null,` +
		`"code":"server_is_overloaded","headers":{"retry-after":"368","retry-after-ms":"368000"}}}`
)

// overloadSampleBody 复现生产回执的 3200 字节 SSE：response.created /
// response.in_progress / keep-alive 注释 / 最后是 event: error + 过载信封。
func overloadSampleBody() []byte {
	head := "event: response.created\n" +
		`data: {"type":"response.created","sequence_number":0}` + "\n\n" +
		"event: response.in_progress\n" +
		`data: {"type":"response.in_progress","sequence_number":1}` + "\n\n"
	tail := "event: error\ndata: " + overloadSampleData + "\n\n"
	const wantLen = 3200
	// 中间用合法 SSE 注释行（`:` 开头）补齐到 3200 字节。
	padding := wantLen - len(head) - len(tail)
	filler := ":" + strings.Repeat("k", padding-2) + "\n"
	return []byte(head + filler + tail)
}

// codexDeclSpec 是 codex 族 responses 探测 spec（走 StreamBodyOnce 通道）。
func codexDeclSpec() domain.ProbeSpec {
	spec := contentSpec(domain.FormatOpenAIResponses)
	spec.CredentialType = credential.TypeCodexPAT
	spec.Credential = "pat-test"
	return spec
}

// codexSearchDeclSpec 是 codex 族 search 探测 spec（one-shot seam，拿不到响应头）。
func codexSearchDeclSpec() domain.ProbeSpec {
	spec := contentSearchSpec()
	spec.CredentialType = credential.TypeCodexPAT
	spec.Credential = "pat-test"
	return spec
}

// errReadBody 是「200 body 读取失败」的 ReadCloser（B18 的夹具）。
type errReadBody struct{}

func (errReadBody) Read([]byte) (int, error) { return 0, errors.New("probe: synthetic read failure") }
func (errReadBody) Close() error             { return nil }

// syntheticTransport 用包内合成 transport 返回固定响应；readErr 为 true 时
// 200 响应体在读取阶段失败（B18：seam 把「200 body 读取错误」压成 status=0）。
func syntheticTransport(status int, body []byte, header http.Header, readErr bool) http.RoundTripper {
	return contentRT(func(*http.Request) (*http.Response, error) {
		resp := contentResponseBytes(status, body, header)
		if readErr {
			resp.Body = errReadBody{}
		}
		return resp, nil
	})
}

// declTruthCase 是一行 B 验收：输入（spec + 上游行为）与结论的精确期望。
type declTruthCase struct {
	name    string
	spec    domain.ProbeSpec
	status  int
	body    []byte
	header  http.Header
	readErr bool

	wantSuccess  bool
	wantStatus   int
	wantError    string
	wantDetail   string
	wantPreview  string
	wantEncoding string
	// wantContentType 非 nil 时断言 raw.ContentType：响应头快照必须**原样回显**，
	// 不伪造（B1 用「指向空串」钉住「没有 Content-Type 就是没有」，而不是
	// 让扫描器识别到文本后补一个 text/event-stream 上去）。
	wantContentType *string
	// forbid 是错误文案里绝不能出现的上游自由文本片段（B1 的泄漏断言）。
	forbid []string
}

// strPtr 给「期望值为空串但必须被断言」的字段一个非 nil 的期望值。
func strPtr(s string) *string { return &s }

// declTruthCases 是 B 表的全部夹具（B1–B15、B17–B19b、B21）。失败的子集会由
// TestProbeDeclEveryFailureHasError 复用（B20）。
func declTruthCases() []declTruthCase {
	errorEvent := func(data string) []byte {
		return []byte("event: error\ndata: " + data + "\n\n")
	}
	return []declTruthCase{
		// B1：生产样例原字节。
		{
			name: "overload-envelope-in-200-stream", spec: codexDeclSpec(),
			status: http.StatusOK, body: overloadSampleBody(), header: nil,
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstreamRateLimit,
			wantEncoding:    domain.ProbeRawEncodingUTF8,
			wantContentType: strPtr(""),
			forbid:          []string{"overload", "368", "Our servers"},
		},
		// B2：同形态但端故障族 + 白名单 code。
		{
			name: "server-error-family-in-200-stream", spec: codexDeclSpec(),
			status:     http.StatusOK,
			body:       errorEvent(`{"type":"error","error":{"message":"boom","code":"server_error"}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstream,
			wantDetail: "code=server_error",
		},
		// B3：凭据族（200 + 流内声明 ⇒ 与 401 同一结论）。
		{
			name: "authentication-family-in-200-stream", spec: codexDeclSpec(),
			status:     http.StatusOK,
			body:       errorEvent(`{"error":{"type":"authentication_error"}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstreamAuth,
			wantDetail: "code=authentication_error",
		},
		// B4：response.failed + 容量族。
		{
			name: "rate-limit-family-in-response-failed", spec: codexDeclSpec(),
			status: http.StatusOK,
			body: []byte("event: response.failed\ndata: " +
				`{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded"}}}` + "\n\n"),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstreamRateLimit,
			wantDetail: "code=rate_limit_exceeded",
		},
		// B5：裸声明（事件名没有 data）⇒ 端点故障族，不再是 stream failed。
		{
			name: "bare-error-event", spec: codexDeclSpec(),
			status: http.StatusOK, body: []byte("event: error\n\n"),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstream,
		},
		// B6：终态前 EOF 才是 stream failed（该常量此后仅此用途）。
		{
			name: "eof-before-terminal", spec: codexDeclSpec(),
			status:     http.StatusOK,
			body:       []byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\n"),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorStreamFailed,
		},
		// B7：response.incomplete 是 noOutput 终态，不是流断。
		{
			name: "incomplete-is-no-output", spec: codexDeclSpec(),
			status: http.StatusOK,
			body: []byte("event: response.incomplete\ndata: " +
				`{"type":"response.incomplete","response":{"error":{"code":"context_length_exceeded"}}}` + "\n\n"),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorNoUsableOutput,
			wantDetail: "code=context_length_exceeded",
		},
		// B8：静态 200 + 额度耗尽声明 ⇒ 容量族（原 missing usable output）。
		{
			name: "static-200-quota-envelope", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusOK, body: []byte(`{"error":{"code":"insufficient_quota"}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstreamRateLimit,
			wantDetail: "code=insufficient_quota",
		},
		// B9：preview 先于声明（error:null 不是声明）。
		{
			name: "static-200-preview-wins-over-null-error", spec: contentSpec(domain.FormatOpenAIChat),
			status:      http.StatusOK,
			body:        []byte(`{"error":null,"choices":[{"message":{"content":"ok"}}]}`),
			wantSuccess: true, wantStatus: http.StatusOK, wantPreview: "ok",
		},
		// B9b：error:null 不算声明。
		{
			name: "static-200-null-error", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusOK, body: []byte(`{"error":null}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorNoUsableOutput,
		},
		// B9c：空对象不算声明。
		{
			name: "static-200-empty-error-object", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusOK, body: []byte(`{"error":{}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorNoUsableOutput,
		},
		// B10：空 body。
		{
			name: "static-200-empty-body", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusOK, body: nil,
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorNoUsableOutput,
		},
		// B11：401 + 同名声明 ⇒ 状态先于族，仍是凭据。
		{
			name: "static-401-credential-envelope", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusUnauthorized, body: []byte(`{"error":{"code":"invalid_api_key"}}`),
			wantStatus: http.StatusUnauthorized, wantError: domain.ProbeErrorUpstreamAuth,
			wantDetail: "code=invalid_api_key",
		},
		// B11b：凭据族 > 4xx 状态（声明 > 状态）。
		{
			name: "static-400-credential-family", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusBadRequest, body: []byte(`{"error":{"code":"invalid_api_key"}}`),
			wantStatus: http.StatusBadRequest, wantError: domain.ProbeErrorUpstreamAuth,
			wantDetail: "code=invalid_api_key",
		},
		// B11c：静态 2xx≠200 且无可用输出 ⇒ upstream error（A18 的 lane 层锚）：
		// 「2xx 一律成功」或「落空串」两种退化都会在这里报红。
		{
			name: "static-201-without-output", spec: contentSpec(domain.FormatOpenAIChat),
			status: http.StatusCreated, body: []byte(`{"status":"incomplete"}`),
			wantStatus: http.StatusCreated, wantError: domain.ProbeErrorUpstream,
		},
		// B12：声明优先于字节——Content-Encoding: gzip 但字节是未压缩的合法 UTF-8。
		{
			name: "gzip-declared-but-uncompressed", spec: codexDeclSpec(),
			status:     http.StatusOK,
			body:       []byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\n"),
			header:     http.Header{"Content-Encoding": {"gzip"}},
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorStreamFailed,
			wantEncoding: domain.ProbeRawEncodingBase64,
		},
		// B13：非法 UTF-8 字节 ⇒ 字节兜底闸门。
		{
			name: "invalid-utf8-body", spec: codexDeclSpec(),
			status: http.StatusOK, body: []byte{0xff, 0xfe, 0x00, 0x41}, header: nil,
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorStreamFailed,
			wantEncoding: domain.ProbeRawEncodingBase64,
		},
		// B14：合法 UTF-8 但含 NUL ⇒ 控制字节闸门。
		{
			name: "nul-control-byte", spec: codexDeclSpec(),
			status: http.StatusOK, body: []byte("a\x00b"), header: nil,
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorStreamFailed,
			wantEncoding: domain.ProbeRawEncodingBase64,
		},
		// B15：文本族也要过控制字节闸门（\x0c 是裸 C0，不在 \t\n\r 例外里）。
		{
			name: "text-family-with-form-feed", spec: codexDeclSpec(),
			status: http.StatusOK, body: []byte("a\x0cb"),
			header:     http.Header{"Content-Type": {"text/plain"}},
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorStreamFailed,
			wantEncoding: domain.ProbeRawEncodingBase64,
		},
		// B17：成功 ≠ preview 非空。
		{
			name: "completed-without-preview", spec: codexDeclSpec(),
			status: http.StatusOK,
			body: []byte("event: response.completed\ndata: " +
				`{"type":"response.completed","response":{"output":[{"type":"message"}]}}` + "\n\n"),
			wantSuccess: true, wantStatus: http.StatusOK, wantPreview: "",
		},
		// B17b：data 里没有 `type` 时取**事件名**（`typ = name` 兜底）：终态仍被
		// 认作 response.completed，成功但 preview 为空。
		{
			name: "completed-without-data-type-uses-event-name", spec: codexDeclSpec(),
			status: http.StatusOK,
			body: []byte("event: response.completed\ndata: " +
				`{"response":{"output":[{"type":"message"}]}}` + "\n\n"),
			wantSuccess: true, wantStatus: http.StatusOK, wantPreview: "",
		},
		// B18：200 body 读取错误 ⇒ seam 压成 status 0，落 probe request failed。
		{
			name: "codex-200-body-read-error", spec: codexDeclSpec(),
			status: http.StatusOK, body: nil, readErr: true,
			wantStatus: 0, wantError: domain.ProbeErrorRequestFailed,
		},
		// B18b：codex 非 200 分支**拿不到响应头**（StreamBodyOnce 的 HTTPError
		// 分支返回 nil header），故 `Retry-After` 头在这条 lane 上不参与判定：
		// 503 + 30s 时间界仍是 upstream error，而不是 static 族会得到的
		// `upstream rate limited`（A3）。这是 seam 限制，不是判定表分叉。
		{
			name: "codex-non-200-ignores-retry-after-header", spec: codexDeclSpec(),
			status:     http.StatusServiceUnavailable,
			body:       nil,
			header:     http.Header{"Retry-After": {"30"}},
			wantStatus: http.StatusServiceUnavailable, wantError: domain.ProbeErrorUpstream,
		},
		// B19a：one-shot search lane 无族键但 body 内有时间界 ⇒ 序 9。
		{
			name: "search-unknown-code-with-retry-after", spec: codexSearchDeclSpec(),
			status:     http.StatusOK,
			body:       []byte(`{"error":{"code":"weird_unknown","headers":{"retry-after":"9"}}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstreamRateLimit,
		},
		// B19c：同一形态但时间界是**数字** ⇒ 与字符串同结论（"时间界存在"是
		// 事实，不因承载类型改变）。
		{
			name: "search-unknown-code-with-numeric-retry-after", spec: codexSearchDeclSpec(),
			status:     http.StatusOK,
			body:       []byte(`{"error":{"code":"weird_unknown","headers":{"retry-after":9}}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstreamRateLimit,
		},
		// B19b：去掉时间界 ⇒ 裸声明（端点故障族）。
		{
			name: "search-unknown-code-without-retry-after", spec: codexSearchDeclSpec(),
			status:     http.StatusOK,
			body:       []byte(`{"error":{"code":"weird_unknown"}}`),
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorUpstream,
		},
		// B21：成功响应体（无 output）上的 Retry-After 不得改写结论。
		{
			name: "success-shape-with-retry-after-header", spec: codexDeclSpec(),
			status: http.StatusOK,
			body: []byte("event: response.completed\ndata: " +
				`{"type":"response.completed","response":{}}` + "\n\n"),
			header:     http.Header{"Retry-After": {"30"}},
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorNoUsableOutput,
		},
		// B21b：**静态族**才是真正踩序 9 前置条件的 lane——B21 走的是 codex 的
		// `noOutput` 支路（`codexScanOutcome` 第 4 段），根本不进判定表；静态族
		// 则会把 `resp.Header` 交给 `extractDecl`。200 + 无声明 + 无可用输出 +
		// `Retry-After` 头 ⇒ 时间界不改写结论，仍是 missing usable output。
		{
			name: "static-200-no-output-with-retry-after-header", spec: contentSpec(domain.FormatOpenAIChat),
			status:     http.StatusOK,
			body:       []byte(`{"choices":[]}`),
			header:     http.Header{"Retry-After": {"30"}},
			wantStatus: http.StatusOK, wantError: domain.ProbeErrorNoUsableOutput,
		},
	}
}

// ---- B 表 ----

// TestProbeDeclTruth 逐行跑 B 表：同一事实（上游声明了什么）在不同承载形态
// （200 流内信封 / 200 静态错误体 / 非 2xx）下必须得到同一结论。
func TestProbeDeclTruth(t *testing.T) {
	require.Len(t, overloadSampleBody(), 3200, "B1 夹具必须是生产样例的 3200 字节")

	for _, tc := range declTruthCases() {
		t.Run(tc.name, func(t *testing.T) {
			rt := syntheticTransport(tc.status, tc.body, tc.header, tc.readErr)
			p := newTestProber(t, rt)
			res, raw := p.ProbeWithRaw(context.Background(), tc.spec)

			require.Equal(t, tc.wantSuccess, res.Success, "error=%q detail=%q", res.Error, res.Detail)
			require.Equal(t, tc.wantStatus, res.StatusCode, "status_code 只反映真实 wire 状态")
			if tc.wantSuccess {
				require.Empty(t, res.Error, "成功出口不得携带错误文案")
				require.Equal(t, tc.wantPreview, res.OutputPreview, "成功判定与预览同源")
			} else {
				require.Equal(t, tc.wantError, res.Error)
				require.Equal(t, tc.wantDetail, res.Detail)
			}
			if tc.wantEncoding != "" {
				require.Equal(t, tc.wantEncoding, raw.Encoding)
			}
			if tc.wantContentType != nil {
				require.Equal(t, *tc.wantContentType, raw.ContentType,
					"content_type 必须原样回显上游声明，不得伪造")
			}
			for _, forbidden := range tc.forbid {
				require.NotContains(t, res.Error+res.Detail, forbidden,
					"上游自由文本 %q 不得进入结果字段", forbidden)
			}
		})
	}
}

// TestProbeDeclEveryFailureHasError 是 B20：每个失败出口都必须带非空 Error——
// 「Success=false && Error==""」是唯一不可接受的组合（规则面板会显示空原因）。
func TestProbeDeclEveryFailureHasError(t *testing.T) {
	sawFailure := 0
	for _, tc := range declTruthCases() {
		if tc.wantSuccess {
			continue
		}
		sawFailure++
		t.Run(tc.name, func(t *testing.T) {
			rt := syntheticTransport(tc.status, tc.body, tc.header, tc.readErr)
			res := newTestProber(t, rt).Probe(context.Background(), tc.spec)
			require.False(t, res.Success)
			require.NotEmpty(t, res.Error, "失败出口必须带固定分类文案")
		})
	}
	require.Greater(t, sawFailure, 15, "B20 必须覆盖全部失败夹具（含 B9b/B9c/B11b/B19a/B19b/B21）")
}

// TestExtractDeclRetryAfterRequiresFailure 钉住序 9 的两个硬条件：
// 时间界只兜底「有声明」或「非 200」的响应；成功响应上的 Retry-After 只是限流
// 提示，不得把「无可用输出」改写成 upstream rate limited。
func TestExtractDeclRetryAfterRequiresFailure(t *testing.T) {
	hdr := http.Header{"Retry-After": {"30"}}

	success := extractDecl(http.StatusOK, "", []byte(`{"choices":[]}`), hdr)
	require.True(t, success.RetryAfter, "头判据只取存在位")
	require.Equal(t, domain.DeclNone, success.Class(), "200 + 无声明 + 时间界仍是 DeclNone")
	require.Empty(t, success.ProbeError(), "DeclNone 只能投影成空串（lane 转 NoUsableOutput）")

	declared := extractDecl(http.StatusOK, "error", nil, hdr)
	require.Equal(t, domain.DeclRateLimited, declared.Class(), "200 + 声明 + 时间界 ⇒ 限流")

	failed := extractDecl(http.StatusInternalServerError, "", nil, hdr)
	require.Equal(t, domain.DeclRateLimited, failed.Class(), "非 200 + 时间界 ⇒ 限流（无族键时时间界覆盖状态）")

	payloadOnly := extractDecl(http.StatusOK, "",
		[]byte(`{"error":{"code":"weird_unknown","headers":{"retry-after-ms":"5000"}}}`), nil)
	require.Equal(t, domain.DeclRateLimited, payloadOnly.Class(), "载荷内的 retry-after-ms 同样是时间界")

	// 数值与字符串必须同结论：只看「时间界存在」，不看承载类型。
	numeric := extractDecl(http.StatusOK, "",
		[]byte(`{"error":{"code":"weird_unknown","headers":{"retry-after":9}}}`), nil)
	require.True(t, numeric.RetryAfter, "数值形态同样是时间界")
	require.Equal(t, domain.DeclRateLimited, numeric.Class())

	// null 不是时间界（gjson.Exists() 对它为 true，不能拿它判「非空」）。
	nulled := extractDecl(http.StatusOK, "",
		[]byte(`{"error":{"code":"weird_unknown","headers":{"retry-after":null}}}`), nil)
	require.False(t, nulled.RetryAfter, "null 只是键出现过，不携带时刻")
	require.Equal(t, domain.DeclUpstream, nulled.Class(), "无时间界的裸声明归端点故障族")
}

// TestExtractDeclStatusIsNeverZeroForDeclarations 钉住 lane 契约：extractDecl 原样
// 使用入参 status（有声明时必须由 lane 传入真实状态，否则序 1 会把一切判成传输
// 失败）。这里直接对函数行为断言，避免将来某条 lane 省掉 status 时静默退化。
func TestExtractDeclStatusIsNeverZeroForDeclarations(t *testing.T) {
	decl := extractDecl(http.StatusOK, "response.failed",
		[]byte(`{"type":"response.failed","error":{"code":"invalid_api_key"}}`), nil)
	require.Equal(t, http.StatusOK, decl.Status, "Status 原样取入参")
	require.True(t, decl.Declared)
	require.Equal(t, "invalid_api_key", decl.Code)
	require.Empty(t, decl.Type, "data.type 是标记，绝不进 Type")
	require.Equal(t, domain.DeclCredential, decl.Class())
}

// ---- D8：AST 允许名单门 ----

// declJudgmentAllowlist 是**唯一允许**出现「无可用输出 / 流失败」两个常量的出口
// 函数集合：它们都是 lane 出口（codexScanOutcome 是 codex 族的唯一判定实现）。
var declJudgmentAllowlist = map[string]bool{
	"probeStatic":       true,
	"probeCodex":        true,
	"imagesRawResult":   true,
	"searchRawResult":   true,
	"codexFormatResult": true,
	"codexScanOutcome":  true,
}

// TestProbeErrorJudgmentAllowlist 是 D8 的结构护栏：解析 internal/probe 的全部
// 非测试 `*.go`，断言 ProbeErrorStreamFailed / ProbeErrorNoUsableOutput 的**包内
// 出现处 ⊆ 允许名单**，且扫描器/提取层/校验面里 0 出现。
//
// 为什么用允许名单而不是计数：判定点回流到 evaluateSSEBlock / scanCodexBody /
// extractDecl / validateCodexSSE 时，计数门只会说「数量变了」，允许名单门直接
// 指出「判定点长到了不该长的函数里」。scanCodexBodyLimit 必须在 0 处出现——
// 扫描器只报事实，不建结论。
func TestProbeErrorJudgmentAllowlist(t *testing.T) {
	const (
		streamFailed = "ProbeErrorStreamFailed"
		noUsable     = "ProbeErrorNoUsableOutput"
	)
	judgment := map[string]bool{streamFailed: true, noUsable: true}

	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	sites := make(map[string][]string) // 函数名 → 命中的常量名
	seen := make(map[string]bool)      // 允许名单函数是否真的存在
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") ||
			strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, entry.Name(), nil, 0)
		require.NoError(t, perr)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if declJudgmentAllowlist[name] {
				seen[name] = true
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if ok && judgment[id.Name] {
					sites[name] = append(sites[name], id.Name)
				}
				return true
			})
		}
	}

	for name, hits := range sites {
		require.True(t, declJudgmentAllowlist[name],
			"%s 出现在 %s 里：判定点只能长在出口函数（%v）", hits, name, sortedKeys(declJudgmentAllowlist))
	}
	for _, must := range []string{"codexScanOutcome", "evaluateSSEBlock", "scanCodexBodyLimit", "extractDecl", "validateCodexSSE"} {
		if declJudgmentAllowlist[must] {
			require.True(t, seen[must], "出口判定函数 %s 必须存在", must)
		} else {
			require.Empty(t, sites[must], "%s 不得包含判定常量（扫描器只报事实）", must)
		}
	}
	// 出口判定实现必须真的有判定（防「删空函数体」式的假绿）。
	require.NotEmpty(t, sites["codexScanOutcome"], "codexScanOutcome 必须承载判定")
}

// sortedKeys 给失败信息一个稳定的函数名列表。
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// TestProbePackageHasNoDuplicateErrorLiterals 钉住不变量 7 的包内一半：本包不得
// 重复 ProbeError* 的**文案**（常量唯一来源在 domain）。判定常量改成字面量会
// 绕过上一条允许名单门。
//
// **本门只守两个判定常量**（ProbeErrorStreamFailed / ProbeErrorNoUsableOutput）：
// 它们是「判定点」的载体，改成字面量会让允许名单门失去抓手。其余 24 条词表的
// 包内重复由 domain 侧的 `TestObserveCoversProbeErrorVocabulary` 负责——不要
// 把这里扩成全词表（那会把一条结构门变成一张需要同步维护的清单）。
func TestProbePackageHasNoDuplicateErrorLiterals(t *testing.T) {
	literals := map[string]bool{
		domain.ProbeErrorStreamFailed:   true,
		domain.ProbeErrorNoUsableOutput: true,
	}
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") ||
			strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, entry.Name(), nil, 0)
		require.NoError(t, perr)
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, uerr := strconv.Unquote(lit.Value)
			require.NoError(t, uerr)
			require.False(t, literals[value],
				"%s 重复了 domain 的固定文案 %q（常量唯一来源不得被字面量绕过）", entry.Name(), value)
			return true
		})
	}
}
