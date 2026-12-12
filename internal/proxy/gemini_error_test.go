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

// TestGeminiStreamNormalEOFNoErrorFrame 上游**正常** EOF（无 `[DONE]`）不是错误：
// 客户端只看到内容帧 + 终止帧，不得补写错误帧。（旧名字/注释说的「已提交流补写
// 错误帧」与断言相反，P6 评审 #7 改正；真中断用例见下两个。）
func TestGeminiStreamNormalEOFNoErrorFrame(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"up-model"}`,
	}, noDone: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent?alt=sse", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), `"error"`, "正常 EOF 不得补写错误帧：%s", rec.Body.String())
}

// TestGeminiStreamAbortWritesEnvelopeSSE P6 评审 #1/#2/#7：首帧后**真中断**
// （上游 hijack 直接关连接），SSE 模式补写的错误帧必须是 data-only 的 google
// 信封，且 `code` 归一成 502/504（网络类 = UNAVAILABLE），**不许 code:0**。
func TestGeminiStreamAbortWritesEnvelopeSSE(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"up-model"}`,
	}, abortAfterFirst: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code, "流已提交：状态码在补写错误帧之前就发出去了")
	raw := rec.Body.String()
	idx := strings.Index(raw, `"error"`)
	require.Greater(t, strings.Index(raw, "hi"), 0, "首帧必须已交付：%s", raw)
	require.Greater(t, idx, 0, "中断后必须补写错误帧：%s", raw)
	require.NotContains(t, raw, "event: ", "gemini 流没有事件名，错误帧也是 data-only")

	errPart := raw[strings.LastIndex(raw, "data: ")+len("data: "):]
	payload := strings.TrimSuffix(errPart, "\n\n")
	require.True(t, json.Valid([]byte(payload)), "错误帧必须是合法 JSON：%q", payload)
	code := gjson.Get(payload, "error.code").Int()
	require.NotZero(t, code, "禁止 code:0（客户端按 code 分类错误）")
	require.Contains(t, []int64{502, 504}, code, "传输层中断按 D7 归一到 502/504：%d", code)
	require.Equal(t, geminiStatus(int(code)), gjson.Get(payload, "error.status").String())
	require.NotEmpty(t, gjson.Get(payload, "error.message").String())
}

// TestGeminiStreamAbortKeepsArrayValidJSON P6 评审 #1：JSON 数组模式下错误帧必须
// **经 geminiFrameWriter** 编码（`,` 分隔 + 本步闭合 `]`），否则实测体会是
//
//	`[{"candidates":…}data: {"error":…}\n\n`
//
// ——既没有闭合 `]` 又混进 SSE 编码。这里用「整体 json.Valid」机械证明。
func TestGeminiStreamAbortKeepsArrayValidJSON(t *testing.T) {
	up := &geminiUpstream{frames: []string{
		`{"choices":[{"delta":{"content":"hi","role":"assistant"},"index":0}],"id":"c1","model":"up-model"}`,
	}, abortAfterFirst: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent", geminiBody))

	raw := strings.TrimSpace(rec.Body.String())
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, strings.HasPrefix(raw, "["), "数组模式必须仍然以 `[` 开头：%q", raw)
	require.True(t, strings.HasSuffix(raw, "]"), "中断路径也必须闭合 `]`：%q", raw)
	require.NotContains(t, raw, "data: ", "数组模式不得混入 SSE 编码：%q", raw)
	require.True(t, json.Valid([]byte(raw)), "整体必须是合法 JSON 数组：%q", raw)

	var frames []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &frames))
	require.Len(t, frames, 2, "内容帧 + 错误帧：%v", frames)
}

// TestGeminiFrameWriterErrFrame 编码器级：SSE 模式 data-only、数组模式 `,{…}]`、
// 空数组（未写过帧）也要产出 `[{…}]`。
func TestGeminiFrameWriterErrFrame(t *testing.T) {
	payload := geminiErrorPayload("boom", http.StatusBadGateway)

	var sse geminiFrameWriter
	frame := sse.errFrame(payload)
	require.True(t, strings.HasPrefix(string(frame), "data: "))
	require.False(t, strings.Contains(string(frame), "event: "))
	require.True(t, strings.HasSuffix(string(frame), "\n\n"))

	// 数组模式未写过任何帧：一次调用就要产出完整的 `[{…}]`。
	var empty geminiFrameWriter
	empty.array = true
	whole := empty.errFrame(payload)
	require.Equal(t, "[", string(whole[:1]))
	require.True(t, json.Valid(whole), string(whole))

	// 数组模式已有帧：errFrame 返回**增量**字节（与 frame 同语义），调用方拼起来
	// 必须仍然是一个合法数组——这正是 P6 #1 的判据。
	var opened geminiFrameWriter
	opened.array = true
	first := opened.frame([]byte(`{"a":1}`))
	combined := append(append([]byte{}, first...), opened.errFrame(payload)...)
	require.True(t, json.Valid(combined), string(combined))
	require.True(t, strings.HasSuffix(string(combined), "}]"), "数组必须由 errFrame 闭合：%s", combined)
}

// TestGeminiStreamAbortAfterDoneClosesArray P6b 的 Important：上游已发
// `data: [DONE]`（-> mapper.Done()==true）后连接非常规终止（hijack 关闭）。
//
// 这是**第三个收尾点**：relay 只在 `err == nil` 时调 `cfg.Terminal`，而 caller 的
// `terminalCloseOut` 会把「已见终态」的读错吞掉走成功出口 ⇒ 既没 `gw.close` 也没
// `errFrame`。修复前实测体：
//
//	[{"candidates":[…],"modelVersion":"up-model"},{"candidates":[…finishReason…}}   ← 无 `]`
//
// 断言：整体 `json.Valid`、以 `]` 收尾、元素数 = 帧数 + 终止帧。
func TestGeminiStreamAbortAfterDoneClosesArray(t *testing.T) {
	up := &geminiUpstream{frames: geminiChatFrames(), abortAfterDone: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code)
	raw := strings.TrimSpace(rec.Body.String())
	require.True(t, strings.HasPrefix(raw, "["), raw)
	require.True(t, strings.HasSuffix(raw, "]"), "终态后中断也必须闭合 `]`：%q", raw)
	require.True(t, json.Valid([]byte(raw)), "整段必须是合法 JSON（少一个 `]` 就不合法）：%q", raw)
	require.NotContains(t, raw, "data: ")

	var frames []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &frames))
	require.Len(t, frames, 3, "两个文本帧 + 终止帧（`[DONE]` 已交付，不得再补错误帧）：%v", frames)
	require.Equal(t, "STOP", gjson.Get(raw, "2.candidates.0.finishReason").String())
}

// TestGeminiStreamAbortAfterDoneSSENoErrorFrame 同一形态的 SSE 模式：终态已交付
// ⇒ 吞错分支**不得**补写错误帧（`closed` 已置位，`errFrame` 返回 nil）。
func TestGeminiStreamAbortAfterDoneSSENoErrorFrame(t *testing.T) {
	up := &geminiUpstream{frames: geminiChatFrames(), abortAfterDone: true}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:streamGenerateContent?alt=sse", geminiBody))

	require.Equal(t, http.StatusOK, rec.Code)
	raw := rec.Body.String()
	require.NotContains(t, raw, `"error"`, "终态已交付，不得再补错误帧：%s", raw)
	require.True(t, strings.HasSuffix(raw, "\n\n"), "SSE 帧必须以空行收尾：%q", raw)
	require.Contains(t, raw, `"finishReason":"STOP"`)
}

// TestGeminiFrameWriterCloseIdempotent `]` 只写一次：正常终止帧写过之后，吞错
// 分支的补写（以及第二次 close / errFrame）都必须无输出——否则体成 `…]]`。
func TestGeminiFrameWriterCloseIdempotent(t *testing.T) {
	var gw geminiFrameWriter
	gw.array = true
	first := gw.close([]byte(`{"a":1}`))
	require.Equal(t, `[{"a":1}]`, string(first))
	require.Nil(t, gw.close(nil), "第二次 close 必须无输出（幂等位）")
	require.Nil(t, gw.errFrame(geminiErrorPayload("boom", 502)), "收尾后不得再追加错误帧")

	// 未打开的数组 + close(nil) 仍要产一个合法空数组（不会发生，但语义要自洽）。
	var empty geminiFrameWriter
	empty.array = true
	require.Equal(t, "[]", string(empty.close(nil)))

	var sse geminiFrameWriter
	require.Equal(t, "data: {\"a\":1}\n\n", string(sse.close([]byte(`{"a":1}`))))
	require.Nil(t, sse.close(nil))
}

// TestGeminiV1BetaUnknownPathIsGoogleEnvelope A8（spec `backlog-behavior-fixes` F4，
// B 裁 I1 扩到方法面）：`/v1beta/*` 的 404 统一 google 信封，覆盖**三族**形态：
//
//	① 未注册动作（`:predict` 等）与未注册形态（双段 `models/x/y`）；
//	② **方法不符**：`PUT …:generateContent` / `PUT /v1beta/models/{model}` /
//	   `DELETE /v1beta/models`——`/v1beta/*` 通配对任意方法生效，BASE 是 405 + 空体，
//	   现在是 404 + google 信封（**已声明的行为变更**，见 router.go 的裁决注释）；
//	③ 动作面的 GET 形态（`GET /v1beta/models/models/x` 这类，`{model}` 吞掉动作段）。
//
// 对照组 `/v1/nope`：非 gemini 前缀必须仍是 `http.NotFound` 的纯文本（`r.NotFound`
// 里的 gemini 分支已随 B 裁删除，非 gemini 前缀走 chi 的默认 404）。**对照组不可
// 省**——只断言 `/v1beta` 那几条，无法区分「按前缀分流」与「所有未匹配路径都换
// 信封」，而后者会悄悄改掉 openai/anthropic 客户端的既有契约。
func TestGeminiV1BetaUnknownPathIsGoogleEnvelope(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	ai := AIRouter(p)

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1beta/models/gemini-2.5-pro:predict"},
		{http.MethodPost, "/v1beta/models/models/x"},
		{http.MethodPost, "/v1beta/cachedContents"},
		// 动作面的 GET 形态（今天已按 404 处理，见 router.go 的发现面注释）。
		{http.MethodGet, "/v1beta/models/models/x"},
		{http.MethodGet, "/v1beta/cachedContents"},
		// 方法不符（B 裁 I1）：BASE = 405 + 空体；现在 = 404 + google 信封。
		// 动作用例（路径命中具体路由、方法不符）与发现面用例（路径命中 GET 路由）
		// 分开列，两条走的是 chi 的不同回溯路径。
		{http.MethodPut, "/v1beta/models/gemini-2.5-pro:generateContent"},
		{http.MethodPut, "/v1beta/models/gemini-2.5-pro"},
		{http.MethodDelete, "/v1beta/models"},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			before := up.callCount()
			rec := httptest.NewRecorder()
			ai.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(geminiBody)))
			require.Equal(t, http.StatusNotFound, rec.Code, "未注册路径/方法必须 404：%s", rec.Body.String())
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"),
				"google 客户端按 JSON 解析错误体，text/plain 会让它报 unmarshal 错")
			var env geminiEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env),
				"404 体必须是 google 信封，实际：%s", rec.Body.String())
			require.Equal(t, http.StatusNotFound, env.Error.Code, "`error.code` 必须是 HTTP 码")
			require.Equal(t, "NOT_FOUND", env.Error.Status, "`error.status` 必须是 google 词")
			require.NotEmpty(t, env.Error.Message)
			require.Equal(t, before, up.callCount(), "未注册路径不得拨上游")
		})
	}

	// 对照组：非 gemini 前缀的 404 形状不变（openai/anthropic 契约）。
	rec := httptest.NewRecorder()
	ai.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/nope", strings.NewReader("{}")))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotEqual(t, "application/json", rec.Header().Get("Content-Type"),
		"非 gemini 前缀不得套 google 信封（这就是分流判据的对照面）")
	require.Contains(t, rec.Body.String(), "404 page not found", "非 gemini 前缀保持 http.NotFound")
}
