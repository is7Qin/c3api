// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// --- gemini 客户端面（spec gemini-client-chat T1）端到端夹具 ---
//
// 与 converted_test.go 的 capturedUpstream 分开：这里**必须**记录出站头
// （A5 的 `X-Goog-Api-Key` 删除断言 + 凭据形态断言），capturedUpstream 只记
// path/body。

// geminiUpstream chat 上游桩：记录路径/头/体，按需回非流式 JSON 或 SSE 帧。
type geminiUpstream struct {
	mu      sync.Mutex
	calls   int
	path    string
	headers http.Header
	body    []byte

	// reply 覆盖非流式响应体（nil = 默认 chat 完成体）。
	reply []byte
	// frames 流式数据帧（每项是不含 "data: " 前缀的 JSON 体）。
	frames []string
	// noDone 流式不写 [DONE]（走 relay 的 Terminal 收尾）。
	noDone bool
	// abortAfterFirst 写完首帧就 hijack 关连接（真中断：不是干净 EOF）。用于
	// 「已提交流补写错误帧」的正例（P6 评审 #7）。
	abortAfterFirst bool
	// abortAfterDone 写完所有帧 + `data: [DONE]` 后 hijack 关连接：客户端已拿到
	// 终态、上游却非常规终止（RST/截断）。P6b 的第三个收尾点就发生在这一形态
	// ——relay 的 Terminal 不会被调用，数组模式的 `]` 必须由 caller 补。
	abortAfterDone bool
	// status 覆盖非流式状态码（0 = 200）。
	status int
}

func (g *geminiUpstream) srv(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			raw = append(raw, buf[:n]...)
			if err != nil {
				break
			}
		}
		g.mu.Lock()
		g.calls++
		g.path = r.URL.Path
		g.headers = r.Header.Clone()
		g.body = raw
		reply, frames, noDone, status := g.reply, g.frames, g.noDone, g.status
		abortAfterFirst, abortAfterDone := g.abortAfterFirst, g.abortAfterDone
		g.mu.Unlock()

		if status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(reply)
			return
		}
		if len(frames) > 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			for i, f := range frames {
				fmt.Fprintf(w, "data: %s\n\n", f)
				fl.Flush()
				if abortAfterFirst && i == 0 {
					// 真中断：hijack 后直接关底层连接（不等响应结束、不发 [DONE]）。
					// 代理侧读到的是连接级错误（statusOf=0），正是 D7 归一的输入。
					if hj, ok := w.(http.Hijacker); ok {
						if conn, _, err := hj.Hijack(); err == nil {
							_ = conn.Close()
						}
					}
					return
				}
			}
			if !noDone {
				fmt.Fprint(w, "data: [DONE]\n\n")
				fl.Flush()
			}
			if abortAfterDone {
				// 终态已交付后的非常规终止：hijack 后直接关连接（无 EOF 语义）。
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
			}
			return
		}
		if reply == nil {
			reply = []byte(`{"id":"c1","object":"chat.completion","model":"up-model",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// callCount 上游调用次数（S2 的「零上游」断言用；`last` 只在确有调用时可调）。
func (g *geminiUpstream) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func (g *geminiUpstream) last(t *testing.T) (string, http.Header, []byte) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.path, g.headers, g.body
}

// newGeminiTestProxy 组配置了 gemini_to_chat 方向的测试代理（上游只说 chat）。
func newGeminiTestProxy(t *testing.T, upstream string) *Proxy {
	t.Helper()
	return newConvertedTestProxy(t, upstream, []domain.RequestFormat{domain.FormatOpenAIChat},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})
}

// geminiBody 最小合法 GenerateContent 请求体。
const geminiBody = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

// geminiPost 构造一个打到 AIRouter 的 gemini 请求（路径由 path 决定）。
func geminiPost(path, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	return req
}

// --- A4a：路由命中 ---

// TestGeminiRoutesHit 两条路由命中、`{model}` 不含 `:action`、裸路径 404。
func TestGeminiRoutesHit(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	ai := AIRouter(p)

	rec := httptest.NewRecorder()
	ai.ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, "generateContent 路由必须命中：%s", rec.Body.String())
	_, _, body := up.last(t)
	require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(body, "model").String(),
		"URL 的 {model} 必须整段是模型名（`:action` 不得被吞进 {model}）")

	// 流式路由：同样命中（数组模式，见 gemini_stream_test.go 的编码断言）。
	rec = httptest.NewRecorder()
	ai.ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:streamGenerateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, "streamGenerateContent 路由必须命中：%s", rec.Body.String())

	// 裸 `/v1beta/models/{model}` **不是动作路由**（chi v5.3.1 会把 `:countTokens`
	// 吞进 `{model}`，所以 T1/S2 都不注册通配）。
	//
	// 断言只钉**红线**、不钉具体状态码（B-M5）：T1 时它是 404（未注册），S2 注册了
	// 同路径的 GET（发现面 models.get）后 POST 变成 405——两者都合法，钉死其中一个
	// 等于把「路由表恰好长什么样」当契约，加一条路由就要改用例。红线是：**POST 裸
	// 路径不得成功、不得被当成动作（该请求零上游调用）**。
	before := up.callCount()
	rec = httptest.NewRecorder()
	ai.ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro", geminiBody))
	require.NotEqual(t, http.StatusOK, rec.Code, "裸 models 路径的 POST 不得成功：%s", rec.Body.String())
	require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest,
		"必须是错误面（404 未注册 / 405 方法不符都算过，不钉具体码）：%d", rec.Code)
	require.Equal(t, before, up.callCount(), "裸路径不计入动作：该请求的上游调用数不得变化")
}

// --- A5：鉴权归一 ---

// TestGeminiAuthNormalization 四种凭据都能过；`X-Goog-Api-Key` 无条件不出网；
// `?key=` 不进日志。
func TestGeminiAuthNormalization(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		mutate func(*http.Request)
	}{
		{name: "authorization_bearer", path: "/v1beta/models/m:generateContent", mutate: func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer ck-1")
		}},
		{name: "x_goog_api_key", path: "/v1beta/models/m:generateContent", mutate: func(r *http.Request) {
			r.Header.Del("Authorization")
			r.Header.Set("X-Goog-Api-Key", "ck-1")
		}},
		{name: "x_api_key", path: "/v1beta/models/m:generateContent", mutate: func(r *http.Request) {
			r.Header.Del("Authorization")
			r.Header.Set("X-Api-Key", "ck-1")
		}},
		{name: "query_key", path: "/v1beta/models/m:generateContent?key=ck-1", mutate: func(r *http.Request) {
			r.Header.Del("Authorization")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &geminiUpstream{}
			srv := up.srv(t)
			p := newGeminiTestProxy(t, srv.URL)
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(geminiBody))
			tc.mutate(req)

			rec := httptest.NewRecorder()
			AIRouter(p).ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, "凭据来源 %s 必须能过鉴权：%s", tc.name, rec.Body.String())

			_, headers, _ := up.last(t)
			require.Empty(t, headers.Values("X-Goog-Api-Key"),
				"`X-Goog-Api-Key` 不得出网（两道防线：normalizeGeminiAuth 无条件 Del + relayDeny 已收编该键，spec F1）")
			require.Empty(t, headers.Values("X-Api-Key"), "`X-Api-Key` 由 relayDeny 剔除")
			require.Equal(t, "Bearer sk-upstream", headers.Get("Authorization"),
				"上游只允许拿到模板凭据，网关 key 不得出网")
		})
	}
}

// TestGeminiAuthUnconditionalHeaderDrop 即使请求带 Bearer（不走归一），
// `X-Goog-Api-Key` 也必须被删除（无条件删除，不是"只在需要时"）。
func TestGeminiAuthUnconditionalHeaderDrop(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/m:generateContent", strings.NewReader(geminiBody))
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("X-Goog-Api-Key", "leaked-key")
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	_, headers, _ := up.last(t)
	require.Empty(t, headers.Values("X-Goog-Api-Key"), "无条件删除：Bearer 存在时也不得带 X-Goog-Api-Key 出网")
}

// TestNonGeminiRouteDoesNotRelayGoogAPIKey A7 的第二半（spec
// `backlog-behavior-fixes` F1）：**非 gemini 路由**带 `X-Goog-Api-Key` ⇒ 上游收不到。
//
// 这条用例证的是 F1 修的那条真实泄漏路径：`normalizeGeminiAuth` 只在
// `/v1beta/*` 上跑，chat 路由根本不经过它 ⇒ 收编进 `relayDeny` 之前，客户端
// 塞的 google 凭据头会原样递给任意上游（哪怕是 openai 兼容上游）。
// 断言同时钉住「凭据位仍只属于模板」——去掉 deny 表项这条会红在
// `X-Goog-Api-Key` 上，去掉模板凭据注入会红在 `Authorization` 上。
func TestNonGeminiRouteDoesNotRelayGoogAPIKey(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	// 组里**没有**任何转换方向 ⇒ chat 客户端走直连车道（不经过 gemini 面的归一）。
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("X-Goog-Api-Key", "gk-client-secret")
	req.Header.Set("X-Api-Key", "ak-client-secret")

	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "chat 直连车道必须命中上游：%s", rec.Body.String())

	path, headers, _ := up.last(t)
	require.Equal(t, "/v1/chat/completions", path, "非 gemini 路由不得改道到 /v1beta（本用例的前提）")
	require.Empty(t, headers.Values("X-Goog-Api-Key"),
		"`X-Goog-Api-Key` 不得随非 gemini 路由出网（与 /v1beta/* 的去向无关）")
	require.Empty(t, headers.Values("X-Api-Key"), "`X-Api-Key` 由 relayDeny 剔除")
	require.Equal(t, "Bearer sk-upstream", headers.Get("Authorization"),
		"凭据位只属于模板凭据")
}

// TestGeminiAuthQueryKeyNotLogged `?key=` 不进日志（日志只记 query 以外的字段；
// 可达证据 = 服务端 access log 不记录 URL query，见 server.go 的 accessLog 调用）。
func TestGeminiAuthQueryKeyNotLogged(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	logPath := filepath.Join(t.TempDir(), "gemini.log")
	logger, err := logx.New("debug", logPath)
	require.NoError(t, err)
	p.log = logger
	t.Cleanup(func() { _ = logger.Close() })

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/m:generateContent?key=ck-1", strings.NewReader(geminiBody))
	req.Header.Del("Authorization")
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	out := string(raw)
	require.Contains(t, out, `"gemini_action":"generate"`, "日志必须带 gemini_action 字段（spec §7）")
	require.Contains(t, out, `"gemini_alt_sse":false`, "日志必须带 gemini_alt_sse 字段（spec §7）")
	require.NotContains(t, out, "ck-1", "`?key=` 的凭据值不得进日志")
}

// --- A6：URL model 注入 ---

// TestGeminiModelFromURL URL 的 `{model}` 覆盖体内同名 `model`，且只留一个键。
func TestGeminiModelFromURL(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	req := geminiPost("/v1beta/models/gemini-2.5-pro:generateContent",
		`{"model":"client-says-other","contents":[{"parts":[{"text":"hi"}]}]}`)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, _, body := up.last(t)
	require.Equal(t, "gemini-2.5-pro", gjson.GetBytes(body, "model").String(), "URL 的模型必须赢")
	require.Equal(t, 1, strings.Count(string(body), `"model"`), "注入后只允许一个 model 键：%s", body)
	require.NotContains(t, string(body), "client-says-other")
}

// TestGeminiDuplicateTopLevelKeyRejected 重复顶层 `model`/`stream` 键 → 400。
func TestGeminiDuplicateTopLevelKeyRejected(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	cases := []string{
		`{"model":"a","model":"b","contents":[{"parts":[{"text":"hi"}]}]}`,
		`{"stream":false,"stream":true,"contents":[{"parts":[{"text":"hi"}]}]}`,
	}
	for _, body := range cases {
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", body))
		require.Equal(t, http.StatusBadRequest, rec.Code, "重复顶层键必须拒：%s → %s", body, rec.Body.String())
		require.Equal(t, "INVALID_ARGUMENT", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	}
	require.Zero(t, up.calls, "被拒请求不得打上游")
}

// --- A12：方向配置三态 ---

// TestGeminiDirectionNotConfigured 未配置方向 → 404 NOT_FOUND（既有语义，不 panic）。
func TestGeminiDirectionNotConfigured(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newConvertedTestProxy(t, srv.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, nil)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, float64(404), gjson.GetBytes(rec.Body.Bytes(), "error.code").Float())
	require.Equal(t, "NOT_FOUND", gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
	require.Zero(t, up.calls, "方向未配置不得打上游")
}

// TestGeminiDirectionConfigured 配置方向 → 200 + gemini 响应形态（模型名回填、
// usageMetadata 三项、无 OpenAI 字段泄漏）。
func TestGeminiDirectionConfigured(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	req := geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	out := rec.Body.Bytes()
	require.Equal(t, "hi", gjson.GetBytes(out, "candidates.0.content.parts.0.text").String())
	require.Equal(t, "model", gjson.GetBytes(out, "candidates.0.content.role").String())
	require.Equal(t, "STOP", gjson.GetBytes(out, "candidates.0.finishReason").String())
	// 透传模式（模板未开隐式映射）下 `modelVersion` 与 chat 的 `model` 同源 = 上游
	// 回显值；隐式映射模式的回填见 gemini_model_test.go（A15）。
	require.Equal(t, "up-model", gjson.GetBytes(out, "modelVersion").String())
	require.Equal(t, float64(3), gjson.GetBytes(out, "usageMetadata.promptTokenCount").Float())
	require.Equal(t, float64(5), gjson.GetBytes(out, "usageMetadata.candidatesTokenCount").Float())
	require.Equal(t, float64(8), gjson.GetBytes(out, "usageMetadata.totalTokenCount").Float())
	require.False(t, gjson.GetBytes(out, "usageMetadata.thoughtsTokenCount").Exists(), "不得下发 thoughtsTokenCount")
	// 不得残留 OpenAI 字段。
	require.False(t, gjson.GetBytes(out, "choices").Exists())
	require.False(t, gjson.GetBytes(out, "object").Exists())
}

// TestGeminiUnregisteredDirectionNoPanic 组里出现**未登记**的方向值时，请求走
// 既有 404 而不是 panic。
//
// 原用例把 `gemini_to_resp` 当作"未登记方向"——T2a 起它是真方向，继续这么写会
// 变成"已登记方向的负例"，鉴别力归零（spec gemini-to-resp §8 A11③）。故：
// 负例改用**真非法值**（`bogus_direction`，过不了 domain.Valid），正例补一条
// 真方向（gemini_to_chat）必须命中上游。
func TestGeminiUnregisteredDirectionNoPanic(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	// 模板声明支持 gemini 会让直通胜出（spec §5.1 直连优先）；本用例要测的是
	// 方向登记的正/负例，故只声明 chat ⇒ 转换车道可达。
	p := newConvertedTestProxy(t, srv.URL,
		[]domain.RequestFormat{domain.FormatOpenAIChat},
		[]domain.ProtocolConvert{domain.ProtocolConvert("bogus_direction")})
	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	})
	require.Equal(t, http.StatusNotFound, rec.Code, "未登记方向 ⇒ 无匹配路由（404），不是 500：%s", rec.Body.String())
	require.Zero(t, up.calls)
}

// TestGeminiRegisteredDirectionPositive 同一路由下**已登记**方向（T1 的
// gemini_to_chat；T2a 的 gemini_to_resp 见 gemini_resp_test.go）必须命中上游并
// 200 —— 与上面的负例配对，防止"把方向登记删掉"时两个用例一起静默通过。
func TestGeminiRegisteredDirectionPositive(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	// 同上：模板不声明 gemini，方向才有机会被选（否则直通胜出，本用例会退化成
	// "直通撞上 chat 上游桩也 200" 的空转）。负例见上一个用例。
	p := newConvertedTestProxy(t, srv.URL,
		[]domain.RequestFormat{domain.FormatOpenAIChat},
		[]domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat})
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/gemini-2.5-pro:generateContent", geminiBody))
	require.Equal(t, http.StatusOK, rec.Code, "已登记方向必须命中上游：%s", rec.Body.String())
	require.Equal(t, 1, up.calls)
}

// TestGeminiDebugFieldsOffByDefault 日志离线（生产默认 info）时不得构造字段：
// 四个 gemini 热路径调用点（`handleGemini` / `geminiNativeCaller.Call` /
// `handleGeminiCountTokens` / `convertedCaller.Call` 的 gemini 客户端分支）都
// 先判 `DebugEnabled()` 再调 `logx.String`/`logx.Bool`（spec
// `backlog-behavior-fixes` F2：光调 `log.Debug` 仍会把字段值算出来）。
//
// 机械判据分两半，都不许省：
//   - `DebugEnabled()` 为假 ⇒ 请求照旧 200，且日志里**一行都没有**那两条 debug 行
//     （守卫在 info 档下真的短路）；
//   - 为真 ⇒ 预期的行与字段**都在**（守卫没有把 debug 面也关掉——这是 F2 的
//     回归面：把 `if` 写成恒假，上面那一半照样绿）。
//
// 「零字段构造」本身不是日志能观测的事实，那半由代码形态 + review 承担
// （与 proxy `AGENTS.md` 里「机械门证不到的那半」同口径）。
func TestGeminiDebugFieldsOffByDefault(t *testing.T) {
	require.False(t, (*logx.Logger)(nil).DebugEnabled())

	t.Run("nil logger 必须 nil-safe", func(t *testing.T) {
		up := &geminiUpstream{}
		srv := up.srv(t)
		p := newGeminiTestProxy(t, srv.URL) // p.log == nil（测试夹具未注入 logger）
		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, "nil logger 必须 nil-safe")
	})

	t.Run("info 档守卫短路：转换车道零 debug 行", func(t *testing.T) {
		up := &geminiUpstream{}
		srv := up.srv(t)
		p := newGeminiTestProxy(t, srv.URL) // gemini 客户端 + 转换方向 ⇒ 打两个 debug 站点
		logPath := filepath.Join(t.TempDir(), "info.log")
		logger, err := logx.New("info", logPath)
		require.NoError(t, err)
		p.log = logger
		t.Cleanup(func() { _ = logger.Close() })
		require.False(t, logger.DebugEnabled(), "本用例的前提：info 档下 DebugEnabled 为假")

		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		out := string(raw)
		require.NotContains(t, out, `"gemini_action"`, "info 档下 handleGemini 不得构造/写出 gemini 字段")
		require.NotContains(t, out, `"gemini_lane"`, "info 档下 convertedCaller 不得构造/写出 gemini_lane")
	})

	t.Run("debug 档四个站点都写真值", func(t *testing.T) {
		// 站点 ①（handleGemini）+ ④（convertedCaller 的 gemini 客户端分支）。
		up := &geminiUpstream{}
		srv := up.srv(t)
		p := newGeminiTestProxy(t, srv.URL)
		logPath := filepath.Join(t.TempDir(), "debug.log")
		logger, err := logx.New("debug", logPath)
		require.NoError(t, err)
		p.log = logger
		t.Cleanup(func() { _ = logger.Close() })

		rec := httptest.NewRecorder()
		AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		raw, err := os.ReadFile(logPath)
		require.NoError(t, err)
		out := string(raw)
		require.Contains(t, out, `"gemini_lane":"converted"`, "转换车道必须记 gemini_lane")
		require.Contains(t, out, `"gemini_action":"generate"`, "动作词必须记 generate")
		require.Contains(t, out, `"gemini_alt_sse":false`, "数组模式必须记 alt_sse=false")

		// 站点 ②（geminiNativeCaller）+ ③（handleGeminiCountTokens）：同一代理，
		// 组里有 gemini 模板 ⇒ 直通车道。
		upNative := &geminiUpstream{}
		srvNative := upNative.srv(t)
		pn := newConvertedTestProxy(t, srvNative.URL, []domain.RequestFormat{domain.FormatGemini}, nil)
		logPathNative := filepath.Join(t.TempDir(), "debug-native.log")
		loggerNative, err := logx.New("debug", logPathNative)
		require.NoError(t, err)
		pn.log = loggerNative
		t.Cleanup(func() { _ = loggerNative.Close() })

		recNative := httptest.NewRecorder()
		AIRouter(pn).ServeHTTP(recNative, geminiPost("/v1beta/models/m:generateContent", geminiBody))
		require.Equal(t, http.StatusOK, recNative.Code, recNative.Body.String())
		recTokens := httptest.NewRecorder()
		AIRouter(pn).ServeHTTP(recTokens, geminiPost("/v1beta/models/m:countTokens", `{"contents":[{"parts":[{"text":"hi"}]}]}`))
		require.Equal(t, http.StatusOK, recTokens.Code, recTokens.Body.String())

		rawNative, err := os.ReadFile(logPathNative)
		require.NoError(t, err)
		outNative := string(rawNative)
		require.Contains(t, outNative, `"gemini_lane":"native"`, "直通车道必须记 gemini_lane=native")
		require.Contains(t, outNative, `"gemini_action":"countTokens"`,
			"countTokens 站点必须记动作词第三值（spec §7 授权的唯一新增值）")
	})
}

// TestGeminiRequestBodyConversions 上游收到的 chat 体是**转换后**的形态（gemini 的
// `contents` 不泄漏，chat 的 `messages` 与 `stream` 正确）。
func TestGeminiRequestBodyConversions(t *testing.T) {
	up := &geminiUpstream{}
	srv := up.srv(t)
	p := newGeminiTestProxy(t, srv.URL)
	rec := httptest.NewRecorder()
	AIRouter(p).ServeHTTP(rec, geminiPost("/v1beta/models/m:generateContent",
		`{"systemInstruction":{"parts":[{"text":"sb"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	path, _, body := up.last(t)
	require.Equal(t, "/v1/chat/completions", path)
	require.False(t, gjson.GetBytes(body, "contents").Exists(), "gemini 字段不得泄漏给 chat 上游")
	require.Equal(t, "system", gjson.GetBytes(body, "messages.0.role").String())
	require.Equal(t, "sb", gjson.GetBytes(body, "messages.0.content").String())
	require.Equal(t, "hi", gjson.GetBytes(body, "messages.1.content").String())
	require.False(t, gjson.GetBytes(body, "stream").Bool(), "非流式请求不得带 stream:true")

	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
}
