// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// responsesWSCompletedFrame 假上游的 response.completed 事件帧（usage 5 计数：
// input 6（gross = uncached 2 + cache_read 1 + cache_write 3）/ output 5 /
// total 11 / cache_read 1 / cache_write 3）。
const responsesWSCompletedFrame = `{"type":"response.completed","response":{"id":"rsp_ws_1","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":6,"output_tokens":5,"total_tokens":11,"input_tokens_details":{"cached_tokens":1,"text_tokens":2,"audio_tokens":0,"cache_write_tokens":3},"output_tokens_details":{"reasoning_tokens":2,"text_tokens":3,"audio_tokens":0}}}}`

// fakeWSHooks 假上游观测面（断言用）。
type fakeWSHooks struct {
	mu      sync.Mutex
	headers []http.Header // 每次握手头快照
	frames  []string      // 收到的客户端帧（原样字节）
	// frameLimit 读取多少个客户端帧后主动关闭（0 = 不主动关闭，等对侧关）
	frameLimit int
}

// fakeResponsesWS 假上游（resp-ws）：同一 /v1/responses 路径接受 WS 升级
// （真实上游无 /ws 后缀），握手头断言（账号鉴权 + beta 头），首个客户端帧后
// 下发事件流（response.created / output_text.delta / response.completed +
// usage），随后每帧回声（{"type":"echo","payload":<原帧>}，双向透传断言用），
// 读满 frameLimit 帧后发 1000 关闭帧。
func fakeResponsesWS(t *testing.T, hooks *fakeWSHooks) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(404)
			return
		}
		hooks.mu.Lock()
		hooks.headers = append(hooks.headers, r.Header.Clone())
		hooks.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer sk-upstream" {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Responses-Websockets") != aiclient.ResponsesWSBetaHeader {
			w.WriteHeader(400)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		streamed := false
		n := 0
		for {
			typ, msg, err := c.Read(context.Background())
			if err != nil {
				return
			}
			hooks.mu.Lock()
			hooks.frames = append(hooks.frames, string(msg))
			hooks.mu.Unlock()
			if !streamed {
				streamed = true
				for _, f := range []string{
					`{"type":"response.created","response":{"id":"rsp_ws_1","model":"gpt-4o"}}`,
					`{"type":"response.output_text.delta","delta":"hi"}`,
					responsesWSCompletedFrame,
				} {
					if err := c.Write(context.Background(), typ, []byte(f)); err != nil {
						return
					}
				}
			}
			payload, err := json.Marshal(map[string]any{"type": "echo", "payload": string(msg)})
			if err != nil {
				return
			}
			if err := c.Write(context.Background(), typ, payload); err != nil {
				return
			}
			n++
			if hooks.frameLimit > 0 && n >= hooks.frameLimit {
				_ = c.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	}))
	return srv
}

// dialResponsesWS 测试客户端：拨网关 /v1/responses（upgrade 头 + 网关 key），
// 返回连接与读到的关闭错误（拨号即失败 → 直接 Fail）。
func dialResponsesWS(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/responses"
	c, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{
		// 网关 key 双载体齐带（auth.go 任一非空即鉴权）：双载体都不得泄漏上游
		HTTPHeader: http.Header{
			"Authorization":    {"Bearer ck-1"},
			"X-Api-Key":        {"ck-1"},
			"X-Client-Version": {"codex-1.2.3"},
		},
		CompressionMode: websocket.CompressionContextTakeover,
	})
	require.NoError(t, err, "gateway WS 握手必须成功")
	return c
}

// readResponsesWSFrame 读取一个文本帧（关闭帧 → Fail）。
func readResponsesWSFrame(t *testing.T, c *websocket.Conn) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, b, err := c.Read(ctx)
	require.NoError(t, err, "read frame: %v", err)
	require.Equal(t, websocket.MessageText, typ)
	return b
}

// readResponsesWSClose 读取关闭帧（断言状态码）。
func readResponsesWSClose(t *testing.T, c *websocket.Conn, code websocket.StatusCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	var ce websocket.CloseError
	require.True(t, errors.As(err, &ce), "expect close frame, got %v", err)
	require.Equal(t, code, ce.Code)
}

// wsTestProxy 构造 resp-ws 模板测试代理 + 网关服务器。
func wsTestProxy(t *testing.T, upstream string, format domain.RequestFormat, logs *captureLogStore) (*Proxy, *httptest.Server) {
	t.Helper()
	p := newTestProxyFormatLogs(t, upstream, format, logs)
	srv := httptest.NewServer(http.HandlerFunc(p.HandleResponsesWS))
	t.Cleanup(srv.Close)
	return p, srv
}

// wsTestProxyBilling 构造注入计费钩子（Prices+Balances+TierPolicy）的 resp-ws
// 测试代理（BillingTier 落库断言用；policy nil = 恒透传）。
func wsTestProxyBilling(t *testing.T, upstream string, prices *fakePriceLookup, policy func(billing.Tier) billing.TierPolicyMode, logs *captureLogStore) (*Proxy, *httptest.Server) {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS}, Models: []string{"gpt-4o"},
	}
	p := newTestProxyTplTimeoutLogs(t, tpl, 1, true, 30*time.Second, logs, &BillingHooks{
		Resolver:   prices,
		Balances:   billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{}}, nil),
		TierPolicy: policy,
	})
	srv := httptest.NewServer(http.HandlerFunc(p.HandleResponsesWS))
	t.Cleanup(srv.Close)
	return p, srv
}

// 端到端主流程：WS 握手（beta 头 + 账号鉴权 + 客户端头透传）、双向事件帧 1:1
// 透传（回声字节一致）、response.completed usage 嗅探计费（5 计数）。
func TestResponsesWSHandshakeAndBidirectionalPassthrough(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 3}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	// 成功行（none）入 usage_logs（放行路径语义，cost=0 不限）——WS usage 嗅探
	// 字段断言照旧
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()

	// 客户端连续发 3 帧（response.create + 2 个中间帧）：全部原样转发上游
	// （首帧模型无映射 → 字节不变），上游读满 3 帧后发 1000 关闭帧。
	f1 := `{"type":"response.create","model":"gpt-4o","input":"hi"}`
	f2 := `{"type":"response.input_text.delta","delta":"typing"}`
	f3 := `{"type":"custom.mid","n":42}`
	for _, f := range []string{f1, f2, f3} {
		require.NoError(t, c.Write(context.Background(), websocket.MessageText, []byte(f)))
	}

	// 事件流 + 回声 + 关闭帧（上游已消费 3 帧 → 正常完成路径）。
	var got []string
	for range 6 {
		got = append(got, string(readResponsesWSFrame(t, c)))
	}
	require.Equal(t, `{"type":"response.created","response":{"id":"rsp_ws_1","model":"gpt-4o"}}`, got[0])
	require.Equal(t, `{"type":"response.output_text.delta","delta":"hi"}`, got[1])
	require.Contains(t, got[2], `"type":"response.completed"`)
	require.Contains(t, got[2], `"input_tokens":6`)
	// 回声帧：payload 与客户端发出字节逐字一致（中间帧零解析零改写直转）
	for i, want := range []string{f1, f2, f3} {
		var echo struct {
			Type    string `json:"type"`
			Payload string `json:"payload"`
		}
		require.NoError(t, json.Unmarshal([]byte(got[3+i]), &echo))
		require.Equal(t, "echo", echo.Type)
		require.Equal(t, want, echo.Payload, "回声帧必须与客户端帧字节一致（零解析透传）")
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	// 握手头断言（上游观测面）：beta 头现役唯一 + 账号鉴权注入 + 客户端头
	// 透传 + 网关 key 不得泄漏（Authorization/x-api-key 双载体）+ hop-by-hop
	// 剔除。
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	require.Len(t, hooks.headers, 1)
	h := hooks.headers[0]
	require.Equal(t, "2026-02-06", h.Get("Responses-Websockets"), "上游握手必须带 beta 头（现役唯一）")
	require.Equal(t, "Bearer sk-upstream", h.Get("Authorization"), "账号鉴权注入")
	require.Equal(t, "codex-1.2.3", h.Get("X-Client-Version"), "客户端头透传")
	require.NotEqual(t, "Bearer ck-1", h.Get("Authorization"), "网关 key 不得直通上游")
	require.Empty(t, h.Get("X-Api-Key"), "x-api-key 载体网关 key 不得直通上游（与 Authorization 同列剔除）")
	// Sec-WebSocket-Key：RFC 6455 要求每个客户端握手必带 key——上游看到的必是
	// 网关自身拨号生成的 key（coder Dial 总是重新生成并覆写，见 dial.go
	// Set("Sec-WebSocket-Key")）；客户端连接级 key 由构造保证不可能直通。
	require.NotEmpty(t, h.Get("Sec-WebSocket-Key"), "上游握手必须携带网关自身生成的 key（RFC 6455 硬性要求）")
	require.Len(t, hooks.frames, 3, "上游收到全部客户端帧")
	require.Equal(t, f1, hooks.frames[0])

	// 用量记录：5 计数 + 成功路径。一行/轮：终态帧之后的回声帧**不是**新轮起点
	// （轮边界 = completed + response.created，§6.1），不另落行。
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(2), lg.InputTokens, "可计费输入 = 线上 input 6 − cached 1 − cache_write 3（P0-2 归一）")
	require.Equal(t, int64(5), lg.OutputTokens)
	require.Equal(t, int64(11), lg.TotalTokens)
	require.Equal(t, int64(1), lg.CacheReadTokens, "input_tokens_details.cached_tokens")
	require.Equal(t, int64(3), lg.CacheCreationTokens, "input_tokens_details.cache_write_tokens")
	require.Equal(t, "gpt-4o", lg.Model)
	require.Equal(t, "", lg.MappedModel)
	require.Equal(t, domain.FormatOpenAIResponsesWS, lg.Format)
	require.Equal(t, int64(1), lg.UserID, "日志归属（鉴权 key 用户）")
	require.Equal(t, int64(1), lg.KeyID)
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "成功路径必须释放并发槽")
}

// ModelMapping 语义：首帧（response.create）模型改写为映射后模型（1 次 sjson
// 往返，非流式中间帧——与 chat/resp 的 setModel 同构）；日志 Model=请求模型、
// MappedModel=映射后模型。
func TestResponsesWSModelMapping(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: up.URL,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS},
		Models:           []string{"gpt-4o"},
		ModelMapping:     map[string]domain.ModelMappingEntry{"gpt-4o": {MappedModel: "o3", Mode: domain.ModelMappingModeExplicit}},
	}
	p := newTestProxyTplTimeoutLogs(t, tpl, 1, true, 30*time.Second, store, nil)
	srv := httptest.NewServer(http.HandlerFunc(p.HandleResponsesWS))
	defer srv.Close()

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 4 { // created/delta/completed/echo → 关闭
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.Contains(t, hooks.frames[0], `"model":"o3"`, "首帧模型必须改写为映射后模型（上游视角）")
	hooks.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, "gpt-4o", lg.Model, "Model = 客户端请求模型")
	require.Equal(t, "o3", lg.MappedModel, "MappedModel = 映射后实际模型")
}

// 客户端在**本轮已完成之后**断开：不 MarkResult（不冷却无辜账号），且不把已
// 结算的轮降级成 abort（§6.1：completed 是吸收态）——用量落在完成轮的结算行里。
// completed 之后的回声帧不是新一轮（无 response.created），故不再有 abort 双轨。
func TestResponsesWSClientAbortRecordsUsage(t *testing.T) {
	up := fakeResponsesWS(t, &fakeWSHooks{frameLimit: 0}) // 不主动关闭，等网关关
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 3 { // created/delta/completed 后立即关闭（echo 不等）
		_ = readResponsesWSFrame(t, c)
	}
	require.NoError(t, c.Close(websocket.StatusNormalClosure, "")) // 客户端主动结束会话

	// 用量在**终态帧处**就已结算（每轮一行），而连接级收尾（含并发槽归还）要等
	// relay 感知客户端关闭 ⇒ 同步点是连接结束（inflight 归零），不是行出现。
	require.Eventually(t, func() bool { return p.Inflight() == 0 }, 3*time.Second, 10*time.Millisecond,
		"relay 必须感知客户端关闭并收尾")
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.logs) >= 1 || p.rec.Pending() > 0 || p.errlog.Queued() > 0
	}, 3*time.Second, 10*time.Millisecond, "relay 必须记录本轮用量")
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	// 一行：断开发生在 completed 之后，而 completed 之后没有 response.created
	// ⇒ 不存在第 2 轮（轮边界 = completed + response.created，§6.1），既不另落
	// abort 行也不多开 err_logs。
	require.Len(t, store.logs, 1, "完成轮一行；completed 之后的杂帧不开新轮")
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType, "完成轮不是错误行（断开不改已结算的轮）")
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(2), lg.InputTokens, "完成轮的 usage 不丢（可计费输入 = 6 − cached 1 − cache_write 3）")
	require.Equal(t, int64(5), lg.OutputTokens)
	require.Equal(t, int64(11), lg.TotalTokens)
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "客户端断开后并发槽必须释放")
}

// 余额预检（WS 路径，与 handleFormat 同判据）：余额负 → 402（握手前 HTTP
// 拒绝，零升级零上游命中）——spec 2026-08-15 语义边界表：快照 <0 拒绝。
func TestResponsesWSInsufficientBalance402(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(500)
	}))
	defer up.Close()
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: -1}}, nil)
	require.NoError(t, bal.Reload(context.Background()), "快照加载（余额 -1）")
	store := &captureLogStore{}
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, store, nil)
	p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, bal, rec)

	// 完整升级请求（upgrade 头齐备）：预检在升级处理前拒绝 → 402 而非握手
	req := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	req.Header.Set("Authorization", "Bearer ck-1")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	recw := httptest.NewRecorder()
	p.HandleResponsesWS(recw, req)

	require.Equal(t, http.StatusPaymentRequired, recw.Code, "body=%s", recw.Body.String())
	require.Contains(t, recw.Body.String(), "insufficient balance", "402 文案说明余额不足")
	require.Zero(t, hits.Load(), "预检拒绝不得拨号上游（零升级）")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "预检在 Acquire 前：不占用并发槽")
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

	require.NoError(t, rec.Close(context.Background()), "Recorder 手动 flush")
}

// 非升级请求 → 400 本地拒绝（无记录，同 invalid JSON 语义）。
func TestResponsesWSRequiresUpgrade400(t *testing.T) {
	up := fakeResponsesWS(t, &fakeWSHooks{})
	defer up.Close()
	p := newTestProxyFormat(t, up.URL, domain.FormatOpenAIResponsesWS)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	p.HandleResponsesWS(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "websocket upgrade required")
	require.Zero(t, p.rec.Pending(), "本地拒绝不记录用量")
}

// 模板不支持 resp-ws → 选号失败：升级后发 error 事件帧 + 关闭（WS 无 HTTP
// 状态码，错误语义经事件帧承载），记录 404 + ErrNoAccount。
func TestResponsesWSSelectErrorFrame(t *testing.T) {
	up := fakeResponsesWS(t, &fakeWSHooks{})
	defer up.Close()
	// 模板只支持 chat：resp-ws 无路由 → ErrFormatUnavailable
	_, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIChat, &captureLogStore{})

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "no account supports this request format", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
}

// 路由分发：AIRouter 的 /v1/responses 按 upgrade 头分流（带 upgrade → resp-ws
// 编排，流式事件直转；无 upgrade → 既有 HTTP responses 处理）。
func TestAIRouterResponsesWSUpgradeDispatch(t *testing.T) {
	up := fakeResponsesWS(t, &fakeWSHooks{frameLimit: 1})
	defer up.Close()
	p := newTestProxyFormat(t, up.URL, domain.FormatOpenAIResponsesWS)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	// 带 upgrade 头 → WS 流程（事件流经路由直转）
	c := dialResponsesWS(t, srv)
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	first := readResponsesWSFrame(t, c)
	require.Contains(t, string(first), `"type":"response.created"`)
	_ = c.Close(websocket.StatusNormalClosure, "")

	// 无 upgrade 头 → 既有 HTTP responses 流程（上游非 WS 请求 → Accept 400）
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hi"}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	rec := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, req)
	require.NotEqual(t, http.StatusUpgradeRequired, rec.Code, "非 upgrade 请求不得按 WS 处理")
}

// blackHoleWSServer 黑洞上游：接受 TCP 连接后挂住不回 101（不写任何字节）——
// 模拟 accept 后永不回复的升级上游。Hijack 后读连接直到客户端断开才返回
// （网关拨号超时放弃 → 连接关闭 → 读错误 → 关连接退出），服务端 teardown
// 不被挂死的 handler 阻塞。coder/websocket 库仅 HTTPClient.Timeout>0 才自包
// ctx 超时（dial.go:78-84）——测试客户端 Timeout=0 → 网关拨号 wrap 的
// wsDialTimeout 是唯一 deadline（与生产装配同形）。
func blackHoleWSServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestResponsesWSBlackHoleDialTimeout 黑洞上游握手超时（红绿核心）：上游
// 接受 TCP 但永不回 101 → 修复前拨号无界等待（failover 循环永久阻塞占死并发
// 槽）。修复后 wrapped ctx 超时 → 静态路 code=0 → failoverLoop 判定
// r.Context().Err()==nil（wrapped ctx 取消不向上传播——原 r.Context() 未取消）
// → 不落 499、按连接级 MarkResult(连接级/5xx 分流) 转移 → 下一轮/耗尽。注入短
// wsDialTimeout（50ms，FailoverAttempts=2 → 总耗时 ~100ms 级）：超时转移
// 必须在秒级完成（修复前此用例读帧 5s 超时即红）。
func TestResponsesWSBlackHoleDialTimeout(t *testing.T) {
	testHealthSink.reset()
	old := wsDialTimeout
	wsDialTimeout = 50 * time.Millisecond
	t.Cleanup(func() { wsDialTimeout = old })

	up := blackHoleWSServer(t)
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	start := time.Now()
	ef := readResponsesWSFrame(t, c)
	require.Contains(t, string(ef), `"type":"error"`)
	require.Contains(t, string(ef), "Upstream request failed", "WS 耗尽 CustomMessage（指针意图：wsSink honor msg）")
	require.Less(t, time.Since(start), 5*time.Second, "超时转移必须在秒级完成（修复前此用例挂死）")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	require.Len(t, testHealthSink.throttlesFor(1), 1, "黑洞超时 → 连接级/5xx 分流惩罚")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "耗尽路径并发槽必须释放")
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNetwork, lg.ErrorType, "code=0 耗尽 → ErrNetwork（非 499/ErrAbort——wrapped ctx 取消不向上传播）")
	require.Equal(t, 0, lg.StatusCode)
	require.NotNil(t, lg.ErrorMessage, "错误文本必须落盘")
	require.Contains(t, *lg.ErrorMessage, "deadline exceeded", "错误文本 = 拨号超时错误原文")
}

// TestResponsesWSHandshakeUnderShortTimeout 短超时下正常握手零变化（行为
// 契约）：注入 200ms 拨号超时（远小于默认 15s，仍 >> 本地握手时长）→ 正常上
// 游完整会话照常（成功记录 + usage 5 计数）——超时上限只咬黑洞上游，正常路径
// 零影响。
func TestResponsesWSHandshakeUnderShortTimeout(t *testing.T) {
	old := wsDialTimeout
	wsDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { wsDialTimeout = old })

	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 4 { // created/delta/completed/echo → 关闭
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType)
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(2), lg.InputTokens, "短超时下正常会话 usage 嗅探照常（可计费输入 = 6 − cached 1 − cache_write 3）")
	require.Equal(t, int64(5), lg.OutputTokens)
	require.Equal(t, int64(11), lg.TotalTokens)
}

// TestResponsesWSFailoverZeroReleasesSlot 防呆（spec 纵深，与 chat/search 同
// 款）：直构 failover_attempts=0（绕过 validate 的 >=1 下限——测试侧 p.cfg 改
// 写等价直构）时新语义 normalized 1..8/default3 → 0 归一为 3。codex WS 的
// 200 成功中继时序竞态导致并发释放延迟，改用 403 确定性拒绝路径验证同一
// normalization：1 次拨号即判 4xx 不重试，lease 经正常路径释放，旧零循环的
// 防呆 Release 语义由正常释放覆盖。
func TestResponsesWSFailoverZeroReleasesSlot(t *testing.T) {
	up, hooks := newCodexWSUpstream(t, []int{403}, 0)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)
	p.cfg.FailoverAttempts = 0 // 直构：绕过 validate 下限 → normalized 3

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	ef := readResponsesWSFrame(t, c)
	require.Contains(t, string(ef), `"type":"error"`, "normalized N=0→3: 4xx path one dial")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.Equal(t, 1, hooks.upgradesN(), "normalized N=0→3: one dial")
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency, "normalized failover must release lease exactly once")
	require.Zero(t, p.rec.Pending(), "4xx path produces no pending (err_logs)")
}

// TestResponsesWSDial4xxPassthrough 静态握手 403 未命中规则，错误帧用固定句，
// 日志保留上游 message；显式放行同一拒绝见 TestWSDialVisibility。
func TestResponsesWSDial4xxPassthrough(t *testing.T) {
	up, hooks := newCodexWSUpstream(t, []int{403}, 0)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	ef := readResponsesWSFrame(t, c)
	require.Contains(t, string(ef), `"type":"error"`)
	require.Equal(t, "upstream rejected request", gjsonString(ef, "error.message"), "403 未命中规则，不透传上游文案")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	require.Equal(t, 1, hooks.upgradesN(), "4xx 确定性拒绝不转移")

	p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "4xx 不 MarkResult（不冷却）")
	require.Zero(t, ri.Concurrency, "4xx 透传也必须释放并发槽")
	require.NoError(t, p.rec.Close(context.Background()), "Recorder 手动 flush")
	require.NoError(t, p.errlog.Close(context.Background()), "errlog 手动 flush（失败行走 err_logs）")
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.Err4xx, lg.ErrorType)
	require.Equal(t, http.StatusForbidden, lg.StatusCode)
	require.NotNil(t, lg.ErrorMessage, "错误文本必须落盘")
	require.Equal(t, "upstream rejected", *lg.ErrorMessage, "日志保留上游 message")
}

// TestResponsesWSDial4xxNoBodyDecoupled 分通道验证：静态拨号 4xx 且上游
// 空 body（SDK DialError 无 body 的等价面）——respBody 只放上游 message（无
// 则空，不再 dialErr 顶替），dialErr 全文走 callErr 通道：用户帧 = 固定网关
// 文案（不含 SDK 拨号文本）、ErrorMessage 落盘 = dialErr 全文（帧与落盘文本
// 来源解耦）。
func TestResponsesWSDial4xxNoBodyDecoupled(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden) // 空 body 4xx——无上游 message
	}))
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	ef := readResponsesWSFrame(t, c)
	require.Contains(t, string(ef), `"type":"error"`)
	require.Contains(t, string(ef), "upstream rejected request", "无上游 message → 帧固定网关文案")
	require.NotContains(t, string(ef), "expected handshake", "dialErr 文本不得上用户帧（分通道）")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	require.NoError(t, p.rec.Close(context.Background()), "Recorder 手动 flush")
	require.NoError(t, p.errlog.Close(context.Background()), "errlog 手动 flush（失败行走 err_logs）")
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.Err4xx, lg.ErrorType)
	require.Equal(t, http.StatusForbidden, lg.StatusCode)
	require.NotNil(t, lg.ErrorMessage, "4xx 空 body 边缘落盘增益（' 裁决接受）")
	require.Contains(t, *lg.ErrorMessage, "but got 403", "落盘含 dialErr 全文（与帧文案解耦）")
}

// TestResponsesWSDial429Failover 静态拨号 429 → 循环 429 分类（Kind429 转移 +
// MarkResult httpStatus 429）：错误文本经 respBody 回传（归一 msg——纯文本经
// 骨架"提取为空直取原文"回退不丢）；耗尽记 Err429 + 状态码 429（WS 无
// Retry-After——固定错误帧文案）。
func TestResponsesWSDial429Failover(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexWSUpstream(t, []int{429}, 0)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	ef := readResponsesWSFrame(t, c)
	require.Contains(t, string(ef), `"type":"error"`)
	require.Contains(t, string(ef), "rate limited", "WS 耗尽 CustomMessage（429 定制文案 honor msg）")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	ths := testHealthSink.throttlesFor(1)
	require.Len(t, ths, 1, "429 → Kind429 惩罚恰一次投递")
	require.Equal(t, domain.ThrottleModeRetryAfter, ths[0].Mode, "seed-429 → retry_after 语义")
	require.Zero(t, ri.Concurrency, "耗尽路径并发槽必须释放")
	require.NoError(t, p.rec.Close(context.Background()), "Recorder 手动 flush")
	require.NoError(t, p.errlog.Close(context.Background()), "errlog 手动 flush（失败行走 err_logs）")
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.Err429, lg.ErrorType)
	require.Equal(t, http.StatusTooManyRequests, lg.StatusCode)
	require.NotNil(t, lg.ErrorMessage, "错误文本必须落盘")
	require.Equal(t, "upstream rejected", *lg.ErrorMessage, "归一错误文本经直取原文回退不丢")
}

// TestResponsesWSDial5xxNormalized 修复性声明（WS 静态拨号 5xx 归一 lastCode）：
// 拨号 5xx → 循环 5xx 分支统一分类——耗尽记录 et=Err5xx + 状态码原样 500 +
// MarkResult httpStatus 5xx（现状 caller_responses_ws.go default 分支归 0 →
// ErrNetwork + httpStatus 0——WS 内部与 codex 5xx 分支不一致；统一后对齐 codex
// 分支与 HTTP 路径，规则 when 匹配面 http_status 恢复真实值）。
func TestResponsesWSDial5xxNormalized(t *testing.T) {
	testHealthSink.reset()
	up, _ := newCodexWSUpstream(t, []int{500}, 0) // 非 200 升级 → 500 拒绝 + JSON 错误体
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	ef := readResponsesWSFrame(t, c)
	require.Contains(t, string(ef), `"type":"error"`)
	require.Contains(t, string(ef), "Upstream request failed", "WS 耗尽 CustomMessage（5xx/network 定制文案 honor msg）")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	p.sched.FlushRules() // MarkResult 异步投递：断言前排空
	ri, ok := p.sched.Runtime(1)
	require.True(t, ok)
	require.Len(t, testHealthSink.throttlesFor(1), 1, "5xx → 连接级/5xx 分流惩罚")
	require.Zero(t, ri.Concurrency, "耗尽路径并发槽必须释放")
	require.NoError(t, p.rec.Close(context.Background()), "Recorder 手动 flush")
	require.NoError(t, p.errlog.Close(context.Background()), "errlog 手动 flush（失败行走 err_logs）")
	store.mu.Lock()
	defer store.mu.Unlock()
	lg := store.logs[0]
	require.Equal(t, domain.Err5xx, lg.ErrorType, "5xx 归一：耗尽记 Err5xx（现状误记 ErrNetwork）")
	require.Equal(t, http.StatusInternalServerError, lg.StatusCode, "5xx 归一：耗尽记录状态码原样 500")
	require.NotNil(t, lg.ErrorMessage, "错误文本必须落盘")
	require.Equal(t, "upstream rejected", *lg.ErrorMessage, "错误文本 = 上游 body message")
}

// --- unit：终态 usage 嗅探（热路径纪律，与 usage_extract.go 单实现共用） ---

func TestResponsesTerminalUsageUnified(t *testing.T) {
	// 命中：completed 帧完整 usage → 5 计数正确
	u, ok := responsesTerminalUsage([]byte(responsesWSCompletedFrame))
	require.True(t, ok)
	require.Equal(t, usageTuple{it: 2, ot: 5, cr: 1, cc: 3}, u, "it'=线上 input 6−cached 1−cache_write 3（归一后）；total 由 buildLog 合成")

	// 未命中：流式中间帧零解析直转
	_, ok = responsesTerminalUsage([]byte(`{"type":"response.output_text.delta","delta":"hi"}`))
	require.False(t, ok)

	// 非终态帧：顶层 type 精确判定——正文/嵌套对象含 "response.completed"
	// 也不命中（无子串预筛，杜绝误命中）。
	u, ok = responsesTerminalUsage([]byte(`{"type":"response.output_text.delta","delta":"hi","meta":{"type":"response.completed"}}`))
	require.False(t, ok)
	require.Zero(t, u, "ok=false 返回零值元组（调用方不更新）")

	// **incomplete 命中**（S2）：WS 裸 data 帧（无 event 行）同样按终端 usage 采。
	u, ok = responsesTerminalUsage([]byte(`{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":6,"output_tokens":5,"input_tokens_details":{"cached_tokens":1,"cache_write_tokens":3}}}}`))
	require.True(t, ok, "incomplete 帧必须命中（截断轮的唯一用量）")
	require.Equal(t, usageTuple{it: 2, ot: 5, cr: 1, cc: 3}, u)

	// **failed 不命中**：帧体也带 response.usage，但失败轮记账走错误行。
	_, ok = responsesTerminalUsage([]byte(`{"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":6,"output_tokens":5}}}`))
	require.False(t, ok, "failed 不得按正常用量计费")

	// 终态帧但 usage 缺失（error 终态形状）→ ok=false 不更新（调用方保留
	// 此前值，不用零值覆盖——统一 missing 语义）。
	u, ok = responsesTerminalUsage([]byte(`{"type":"response.completed","response":{"id":"r"}}`))
	require.False(t, ok)
	require.Zero(t, u)
}

// TestRelayClassifyCloseFramePriority 分类单元测试（确定性）：上游关闭帧
// 与客户端循环并发写失败（net.ErrClosed）的槽位组合——正常关闭帧恒优先
// （写失败只归因网络错误，无关闭帧时才判错）；客户端断开恒 abort；错误
// 关闭帧/失联恒 连接级/5xx 分流。错误槽兜底优先级 upErr > pingErr > upClose
// （错误关闭帧）。修复前写失败与关闭帧竞争 upErr 首写，先记录即误判
// （健康上游被冷却）。
func TestRelayClassifyCloseFramePriority(t *testing.T) {
	normal := &websocket.CloseError{Code: websocket.StatusNormalClosure}
	goingAway := &websocket.CloseError{Code: websocket.StatusGoingAway}
	errClose := &websocket.CloseError{Code: websocket.StatusInternalError}
	writeFail := net.ErrClosed
	clientClose := &websocket.CloseError{Code: websocket.StatusNormalClosure}
	timeout := errors.New("pong timeout")

	tests := []struct {
		name      string
		upClose   *websocket.CloseError
		upErr     error
		clientErr error
		pingErr   error
		want      relayEnd
		wantErr   error
	}{
		// --- 单槽独占（基线） ---
		{"正常关闭帧独占 → 成功", normal, nil, nil, nil, relayEndUpstreamClosed, nil},
		{"1001 离开帧独占 → 成功", goingAway, nil, nil, nil, relayEndUpstreamClosed, nil},
		{"错误关闭帧独占 → 错误", errClose, nil, nil, nil, relayEndUpstreamError, errClose},
		{"写失败独占 → 错误（归因网络）", nil, writeFail, nil, nil, relayEndUpstreamError, writeFail},
		{"ping 超时独占 → 错误", nil, nil, nil, timeout, relayEndUpstreamError, timeout},
		{"客户端断开独占 → abort", nil, nil, clientClose, nil, relayEndClientAbort, clientClose},

		// --- 正常关闭帧优先于一切（并发写失败不得推翻关闭帧） ---
		{"正常关闭帧 + 并发写失败 → 成功", normal, writeFail, nil, nil, relayEndUpstreamClosed, nil},

		// --- 错误槽兜底优先级 upErr > pingErr > upClose ---
		{"写失败优先于 ping 超时 → 错误（诊断取 upErr）", nil, writeFail, nil, timeout, relayEndUpstreamError, writeFail},
		{"ping 超时优先于错误关闭帧 → 错误（诊断取 pingErr）", errClose, nil, nil, timeout, relayEndUpstreamError, timeout},
		{"错误关闭帧 + 写失败 → 错误（诊断取 upErr）", errClose, writeFail, nil, nil, relayEndUpstreamError, writeFail},

		// --- 客户端断开分支（仅正常关闭帧可超越） ---
		{"客户端断开 + 写失败 → abort", nil, writeFail, clientClose, nil, relayEndClientAbort, clientClose},
		{"客户端断开 + 错误关闭帧 → abort", errClose, nil, clientClose, nil, relayEndClientAbort, clientClose},
		{"正常关闭帧 + 并发客户端断开 → 成功（流已完成）", normal, nil, clientClose, nil, relayEndUpstreamClosed, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 本表全部是「本轮未读到终态帧」的组合（completed=false）：终态帧事实的
			// 分支见 TestRelayClassifyCompletedTerminalFrame。
			end, endErr := relayClassify(tt.upClose, tt.upErr, tt.clientErr, tt.pingErr, false)
			require.Equal(t, tt.want, end)
			require.Equal(t, tt.wantErr, endErr)
		})
	}
}

// TestRelayClassifyWSIdleTimeout 网关分类（SDK 侧 P8c 的对应面）：WS 读空闲
// 超时是**普通上游错误**（既不是关闭帧，也不是客户端断开）→ 计冷却、客户端收
// 1011、不重试也不归还缓存。哨兵有意不包装 context.DeadlineExceeded——SDK 侧
// 用独立 errors.New 保证这一点，否则会与"续接 ACK 期限到"的 fail-closed 分支
// （ws_relay.go 的 errors.Is(err, context.DeadlineExceeded)）交叉，把已缓冲帧
// 整批弃置。
func TestRelayClassifyWSIdleTimeout(t *testing.T) {
	idle := codexsdk.ErrWSIdleTimeout
	require.False(t, errors.Is(idle, context.DeadlineExceeded),
		"空闲超时哨兵不得包装 DeadlineExceeded（续接 ACK 分支会误判）")

	end, endErr := relayClassify(nil, idle, nil, nil, false)
	require.Equal(t, relayEndUpstreamError, end, "读空闲超时按上游错误计冷却")
	require.ErrorIs(t, endErr, codexsdk.ErrWSIdleTimeout)
	require.Equal(t, websocket.StatusInternalError, wsCloseStatus(endErr),
		"WS 上以 1011 传播（与其它上游网络错误同形）")

	// 与心跳失联并存：诊断取 upErr（首因是读空闲，不是 ping 超时）
	end, endErr = relayClassify(nil, idle, nil, errors.New("pong timeout"), false)
	require.Equal(t, relayEndUpstreamError, end)
	require.ErrorIs(t, endErr, codexsdk.ErrWSIdleTimeout)

	// 客户端同时断开仍归 abort（不计冷却）——既有槽位优先级不变
	clientClose := &websocket.CloseError{Code: websocket.StatusNormalClosure}
	end, endErr = relayClassify(nil, idle, clientClose, nil, false)
	require.Equal(t, relayEndClientAbort, end)
	require.Equal(t, clientClose, endErr)
}

// TestRelayClassifyAllSlotsEmptyNoTypedNilError 是 typed-nil 回归：
// 三个错误槽全空且未读到终态帧时，旧实现会返回
// `upClose`（nil *websocket.CloseError）装进 error 接口 ⇒ 非 nil 接口；
// 下游 causeMessage 调 err.Error() 在 nil 接收者上调用值方法 → panic
// （历史事故：TestRelayWSImplicitWriteFailureOrdering 被拖成 20 分钟挂起）。
func TestRelayClassifyAllSlotsEmptyNoTypedNilError(t *testing.T) {
	end, endErr := relayClassify(nil, nil, nil, nil, false)
	require.Equal(t, relayEndUpstreamError, end)
	require.Nil(t, endErr, "全空槽不得把 typed-nil *websocket.CloseError 装进 error 接口")
	require.Equal(t, websocket.StatusInternalError, wsCloseStatus(endErr))
}

// TestRelayClassifyCompletedTerminalFrame 「已读到本轮终态帧」是分类的第一输入
// （spec §3 归因表）：读到即完成，之后是谁先断都不改归属——客户端收到完整响应
// 后干净关闭（1000）或裸断（无关闭帧的读失败）都不得记成「已中止」。
// 对照组（completed=false 的同一条客户端关闭）证明这不是把 abort 语义放宽。
func TestRelayClassifyCompletedTerminalFrame(t *testing.T) {
	cleanClose := &websocket.CloseError{Code: websocket.StatusNormalClosure}
	bareDisconnect := io.ErrUnexpectedEOF // 裸断：无关闭帧的读失败
	upWriteFail := net.ErrClosed

	for _, tt := range []struct {
		name      string
		upClose   *websocket.CloseError
		upErr     error
		clientErr error
		pingErr   error
	}{
		{"终态帧后客户端干净关闭", nil, nil, cleanClose, nil},
		{"终态帧后客户端裸断", nil, nil, bareDisconnect, nil},
		{"终态帧后上游正常关闭帧 + 写失败", &websocket.CloseError{Code: websocket.StatusNormalClosure}, upWriteFail, nil, nil},
		{"终态帧后上游错误关闭帧", &websocket.CloseError{Code: websocket.StatusInternalError}, nil, nil, nil},
		{"终态帧后心跳失联", nil, nil, nil, errors.New("pong timeout")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			end, endErr := relayClassify(tt.upClose, tt.upErr, tt.clientErr, tt.pingErr, true)
			require.Equal(t, relayEndUpstreamClosed, end, "已读终态帧 ⇒ 本轮完成（error_type=none）")
			require.NoError(t, endErr, "完成轮不产出收尾错误（不落 err_logs）")
		})
	}

	// 对照组：同一条客户端干净关闭，但**未**读到终态帧 ⇒ 仍是 abort。
	end, endErr := relayClassify(nil, nil, cleanClose, nil, false)
	require.Equal(t, relayEndClientAbort, end)
	require.Equal(t, cleanClose, endErr)
}

// TestResponsesWSConcurrentWriteClose 端到端竞态复现：上游关闭帧与客户端
// 活跃写帧并发——客户端持续写帧（flood），假上游读满 1 帧后立即流式下发 +
// 发 1000 关闭帧（不再读帧）。网关侧 up-loop 解码关闭帧的同时 client-loop
// 的 up.Write 必然失败（net.ErrClosed）——修复后关闭帧独立槽位 + 分类优先
// → 恒成功（200 ErrNone + 5 计数 usage）；修复前两错误竞争 upErr 首写，
// 写失败先记录即误判 连接级/5xx 分流（健康上游被冷却）。
func TestResponsesWSConcurrentWriteClose(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	// 首帧触发上游事件流 + 关闭
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))

	// 持续写帧：制造"客户端循环写失败"与"上游关闭帧"并发（竞态窗口）
	floodDone := make(chan struct{})
	go func() {
		defer close(floodDone)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`))
			cancel()
			if err != nil {
				return // 网关关闭后写失败即停
			}
		}
	}()

	seenCompleted := false
	for range 4 { // created/delta/completed/echo 完整透传
		f := readResponsesWSFrame(t, c)
		if strings.Contains(string(f), `"type":"response.completed"`) {
			seenCompleted = true
		}
	}
	require.True(t, seenCompleted, "response.completed 必须完整透传")
	// 网关必须判成功（1000 关闭帧）——误判 连接级/5xx 分流 时客户端收到 1011
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)
	<-floodDone

	// 成功分类：ErrNone 200 + 5 计数 usage（并发写失败不得推翻关闭帧）
	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, domain.ErrNone, lg.ErrorType, "正常关闭帧优先 → 成功（不得误判冷却）")
	require.Equal(t, http.StatusOK, lg.StatusCode)
	require.Equal(t, int64(2), lg.InputTokens, "可计费输入 = 6 − cached 1 − cache_write 3")
	require.Equal(t, int64(5), lg.OutputTokens)
	require.Equal(t, int64(11), lg.TotalTokens)
	require.Equal(t, int64(1), lg.CacheReadTokens)
	require.Equal(t, int64(3), lg.CacheCreationTokens)
}

// --- WS service_tier 计费接入（首帧 tier 提取 + 策略 + BillingTier 落库） ---

// TestResponsesWSBillingTierFast service_tier=fast（passthrough 默认）：首帧原样
// 透传上游（含字段）；BillingTier="fast" 落库，Cost 按 fast 倍率（240 ≠ auto
// 120）——WS 恒 auto 计费的金额错收修复钉死。
func TestResponsesWSBillingTierFast(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"fast","input":"hi"}`)))
	for range 4 { // created/delta/completed/echo → 关闭
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.Contains(t, hooks.frames[0], `"service_tier":"fast"`, "passthrough（默认）：首帧原样透传")
	hooks.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, "fast", lg.BillingTier, "WS service_tier=fast → BillingTier=fast 落库")
	require.Equal(t, int64(240), lg.Cost, "fast ×2.0：120×2 = 240 毫分（与 HTTP 同价；可计费输入 it'=6−1−3=2 → 2×10+5×20=120 毫分，cr/cc 车道本例无缓存价 → 0）")
}

// TestResponsesWSBillingTierAuto 无 service_tier：BillingTier="auto"（与 HTTP
// 一致，billing_test.go:148 钉死同款语义），Cost 按基础价 120。
func TestResponsesWSBillingTierAuto(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 4 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	frames := hooks.frames
	hooks.mu.Unlock()
	require.Len(t, frames, 1)
	require.NotContains(t, frames[0], `"service_tier"`, "未命中强制档不能把计费默认值 auto 写入首帧")

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, "auto", lg.BillingTier, "WS 无 service_tier → BillingTier=auto")
	require.Equal(t, int64(120), lg.Cost, "auto 基础价：it'=6−1−3=2 → 2×10 + 输出 5×20 = 120 毫分（缓存车道单独计价，本例无缓存价 → 0）")
}

// TestResponsesWSQuotaDeductedByFinalCost 跨路径回归：resp-ws 会话
// 结束经 finish 按最终 Cost 扣 Key 额度（auto 120 毫分，非 TotalTokens=11）——
// WS 与 HTTP 面共用同一额度扣减源。
func TestResponsesWSQuotaDeductedByFinalCost(t *testing.T) {
	// Given
	up := fakeResponsesWS(t, &fakeWSHooks{frameLimit: 1})
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
	require.NoError(t, bal.Reload(context.Background()))
	p.bill.Balances = bal // WS guard 余额预检需快照命中（BillingCapture 翻转后生效）
	probe := enableKeyQuota(t, p, 100000)

	// When：一次完整 WS 会话（created/delta/completed/echo → 关闭）
	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
	for range 4 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	// Then：relay 会话收尾异步于关闭帧 → 有界轮询 consumed 收敛
	require.Eventually(t, func() bool { return probe.consumed() == 120 }, 3*time.Second, 10*time.Millisecond,
		"WS 按最终 Cost 扣额度（120 ≠ TotalTokens 11）")
	require.NoError(t, p.rec.Close(context.Background()))
}

// TestResponsesWSBillingTierStrip strip 策略：首帧改写点（relayWS）删
// service_tier 字段（sjson.DeleteBytes 字节级）——上游帧不含该字段；剥离路径
// 计费照常（tier 已提取 → fast 档 240）。
func TestResponsesWSBillingTierStrip(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip }, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"fast","input":"hi"}`)))
	for range 4 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.NotContains(t, hooks.frames[0], "service_tier", "strip 策略：上游帧不得含 service_tier 字段")
	require.Contains(t, hooks.frames[0], `"type":"response.create"`, "其余字段原样保留")
	require.Contains(t, hooks.frames[0], `"input":"hi"`)
	hooks.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, "fast", lg.BillingTier, "剥离路径计费照常（tier 已提取）")
	require.Equal(t, int64(240), lg.Cost, "strip 路径同归一后基础价 ×2.0：120×2 = 240")
}

// TestResponsesWSBillingTierReject reject 策略：Select 前拒绝——客户端收到 error
// 事件帧 + 1000 关闭（同 selectErrorMessage 路径），上游零命中；ErrBilling 走
// err_logs（usage_logs 无明细），拒绝记录带 tier。
func TestResponsesWSBillingTierReject(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"fast","input":"hi"}`)))
	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "service_tier rejected by gateway policy", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "reject 在 Select 前：不得拨号上游")
	hooks.mu.Unlock()
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

	// 记录投递与错误帧写出并发：等 enqueue 落地（或已入队）再排空，防 Close
	// 先置 closed 把投递变丢弃（同 abort 双轨测试的 Eventually 模式）。
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.logs) >= 1 || p.errlog.Queued() > 0
	}, 3*time.Second, 10*time.Millisecond, "reject 必须投递 err_logs")
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "拒绝行走 err_logs（usage_logs 无明细）")
	require.Equal(t, domain.ErrBilling, store.logs[0].ErrorType)
	require.Equal(t, http.StatusBadRequest, store.logs[0].StatusCode)
	require.Equal(t, "fast", store.logs[0].BillingTier, "拒绝记录带 tier（rm 已注入 ctx）")
}

// TestResponsesWSBillingTierUltrafast ultrafast 档（passthrough 默认）：首帧原样
// 透传；BillingTier=ultrafast 落库；Cost 722 = 2×6e7 + 5×1.2e8 + 1×30000 +
// 3×750000（(722,280,000+5e5)/1e6 = 722）；缓存单价快照 30000/750000 端到端。
func TestResponsesWSBillingTierUltrafast(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, nil, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"ultrafast","input":"hi"}`)))
	for range 4 { // created/delta/completed/echo → 关闭
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.Contains(t, hooks.frames[0], `"service_tier":"ultrafast"`, "passthrough（默认）：首帧原样透传")
	hooks.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, "ultrafast", lg.BillingTier, "WS service_tier=ultrafast → BillingTier=ultrafast 落库")
	require.Equal(t, int64(722), lg.Cost, "2×6e7 + 5×1.2e8 + 1×30000 + 3×750000 → 722 毫分")
	require.Equal(t, int64(30000), *lg.PriceCacheReadMillis, "缓存读单价快照（ultrafast 变体端到端）")
	require.Equal(t, int64(750000), *lg.PriceCacheCreationMillis, "缓存写单价快照（ultrafast 变体端到端）")
}

// TestResponsesWSBillingTierUltrafastPolicyStrip ultrafast 档 strip 策略：首帧
// 改写点删 service_tier 字段——上游帧不含该字段；剥离路径计费照常 722。
func TestResponsesWSBillingTierUltrafastPolicyStrip(t *testing.T) {
	hooks := &fakeWSHooks{frameLimit: 1}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyStrip }, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"ultrafast","input":"hi"}`)))
	for range 4 {
		_ = readResponsesWSFrame(t, c)
	}
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Len(t, hooks.frames, 1)
	require.NotContains(t, hooks.frames[0], "service_tier", "strip 策略：上游帧不得含 service_tier 字段")
	hooks.mu.Unlock()

	require.NoError(t, p.rec.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1)
	lg := store.logs[0]
	require.Equal(t, "ultrafast", lg.BillingTier, "剥离路径计费照常（tier 已提取）")
	require.Equal(t, int64(722), lg.Cost, "strip 路径同 ultrafast 单价：722 毫分")
}

// TestResponsesWSBillingTierUltrafastPolicyReject ultrafast 档 reject 策略：
// Select 前拒绝——客户端收到 error 事件帧 + 1000 关闭，上游零命中；ErrBilling
// 走 err_logs（usage_logs 无明细），拒绝记录 tier=ultrafast。
func TestResponsesWSBillingTierUltrafastPolicyReject(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{
		entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
		variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariantsWithUltrafast()},
	}, func(billing.Tier) billing.TierPolicyMode { return billing.TierPolicyReject }, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":"ultrafast","input":"hi"}`)))
	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "service_tier rejected by gateway policy", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "reject 在 Select 前：不得拨号上游")
	hooks.mu.Unlock()
	require.Zero(t, p.rec.Pending(), "预用量拒绝不产生明细 pending")

	// 记录投递与错误帧写出并发：等 enqueue 落地（或已入队）再排空。
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.logs) >= 1 || p.errlog.Queued() > 0
	}, 3*time.Second, 10*time.Millisecond, "reject 必须投递 err_logs")
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Len(t, store.logs, 1, "拒绝行走 err_logs（usage_logs 无明细）")
	require.Equal(t, domain.ErrBilling, store.logs[0].ErrorType)
	require.Equal(t, http.StatusBadRequest, store.logs[0].StatusCode)
	require.Equal(t, "ultrafast", store.logs[0].BillingTier, "拒绝记录带 tier（rm 已注入 ctx）")
}

// TestResponsesWSBillingTierTypeError 类型错误（非 string/null）：400 错误帧 +
// 无记录（同 HTTP caller.go 类型错误 400 无记录语义；ErrBilling 只用于 reject
// 路径），不升级。
func TestResponsesWSBillingTierTypeError(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxyBilling(t, up.URL, &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}, nil, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","service_tier":123,"input":"hi"}`)))
	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "invalid request body: service_tier must be a string", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "类型错误不得拨号上游")
	hooks.mu.Unlock()
	require.Zero(t, p.rec.Pending(), "类型错误无记录（同 HTTP 400 无记录语义）")
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "类型错误不产生任何记录（usage_logs + err_logs 均无）")
}

// TestResponsesWSDuplicateModelKey 首帧顶层重复 model/stream：与 HTTP 入口同一
// 条规则（路由读首个、上游多按末个生效 ⇒ 模型白名单可被绕过）。拒绝点在选号与
// 拨号之前：只回一个错误帧 + 正常关闭，零上游帧、零账号槽、零记录。
func TestResponsesWSDuplicateModelKey(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":"gpt-4o","model":"other-model","input":"hi"}`)))

	frame := readResponsesWSFrame(t, c)
	var ev struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(frame, &ev))
	require.Equal(t, "error", ev.Type)
	require.Equal(t, "invalid request body: duplicate model key", ev.Error.Message)
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "重复键不得拨号上游")
	hooks.mu.Unlock()
	require.Zero(t, p.rec.Pending(), "重复键无记录（与 HTTP 400 同语义）")
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs, "拒绝不产生任何记录")
}

// TestResponsesWSInvalidJSONFirstFrame 首帧非法 JSON → 错误帧 + 正常关闭、零上游
// 拨号、零记录（与 HTTP 入口「invalid JSON」400 同语义）。这条同时是扫描器
// （duplicateTopLevelKey）与 gjson 的 json.Valid 前置假设的显式兑现：否则畸形帧
// 会退化成「model 提取为空 → 路由 fail-closed」，错误面模糊。
func TestResponsesWSInvalidJSONFirstFrame(t *testing.T) {
	hooks := &fakeWSHooks{}
	up := fakeResponsesWS(t, hooks)
	defer up.Close()
	store := &captureLogStore{}
	p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, store)

	c := dialResponsesWS(t, srv)
	defer c.CloseNow()
	require.NoError(t, c.Write(context.Background(), websocket.MessageText,
		[]byte(`{"type":"response.create","model":`)))

	frame := readResponsesWSFrame(t, c)
	require.Contains(t, string(frame), "invalid request body: invalid JSON")
	readResponsesWSClose(t, c, websocket.StatusNormalClosure)

	hooks.mu.Lock()
	require.Empty(t, hooks.frames, "畸形帧不得拨号上游")
	hooks.mu.Unlock()
	require.Zero(t, p.rec.Pending())
	require.NoError(t, p.rec.Close(context.Background()))
	require.NoError(t, p.errlog.Close(context.Background()))
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Empty(t, store.logs)
}
