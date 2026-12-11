// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
)

// chat_to_gemini 的反向接线（spec §4.2/§4.3）：这三条与 T1 冻结在
// `gemini_test.go` 的客户端面用例互补——那边钉「gemini 客户端 => 某上游」，
// 这里钉「某客户端 => gemini 上游」以及 gemini 从「不可路由」变成「可路由」后
// 必须仍然 fail-closed 的那一格。

// TestGeminiRoutableWithoutCallerFailsClosed A10 的结构前提 + 行为结论：
//
// gemini 进了 `RoutableFormats()` 之后，`supported_formats` 含 gemini 的模板
// **能选出账号**，但 `p.callers` 里没有 gemini 键（原生直通未实现）——
// `route.caller` 为 nil。若不做守卫，pipeline 会走到 `caller.Call(...)` 的 nil
// 接口调用 panic（500/崩溃）；守卫把它归到 `api.ErrFormatUnavailable`，再由既有
// 转换回退 + `statusFor` 落到 **404**（与「方向未配置」同一个客户端面语义）。
//
// 断言顺序刻意是先结构、后行为：`p.callers[gemini] == nil` 一旦将来被填上
// （真做了原生直通），本用例的鉴别力就归零，必须在这里红而不是静默通过。
func TestGeminiRoutableWithoutCallerFailsClosed(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatGemini}, nil)

	require.Nil(t, p.callers[domain.FormatGemini], "gemini 没有原生直通 caller：本用例的前提")
	require.Contains(t, domain.RoutableFormats(), domain.FormatGemini, "gemini 必须可路由（否则本用例在测另一件事）")

	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	})
	require.Equal(t, http.StatusNotFound, rec.Code, "可路由但无 caller ⇒ fail-closed 404（不是 panic/500）：%s", rec.Body.String())
	require.Equal(t, float64(404), gjson.GetBytes(rec.Body.Bytes(), "error.code").Float())
	require.Equal(t, "NOT_FOUND", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	require.Zero(t, up.calls, "选号被整段跳过：一次上游都不打")
}

// TestGeminiClientFormatDoesNotStealOtherFormats gemini 进 RoutableFormats 后，
// 四格式的客户端面零变化：模板只支持 chat 时，chat 请求照旧直连（不是被 gemini
// 的路径分支配走）。
func TestGeminiClientFormatDoesNotStealOtherFormats(t *testing.T) {
	up := &capturedUpstream{}
	srv := up.srv(t)
	defer srv.Close()
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleChat(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, _, _ := up.last(t)
	require.Equal(t, "/v1/chat/completions", path, "客户端 chat 直连不得被 gemini 路径影响")
}
