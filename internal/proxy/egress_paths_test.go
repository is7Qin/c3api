// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/egress"
)

// egressFaceUpstream 逐面覆盖用的万能上游替身：按路径给出最小合法响应，并记录
// **是否见到出口标记头**（spec §9.3 的"出口可辨识"判据——`httptest` 下 RemoteAddr
// 对直连与经代理恒是 127.0.0.1，只能靠替身注入的头判定）。
type egressFaceUpstream struct {
	*httptest.Server

	mu       sync.Mutex
	paths    []string
	hits     int
	markedIn int // 带标记头的请求数
}

func newEgressFaceUpstream(t *testing.T) *egressFaceUpstream {
	t.Helper()
	u := &egressFaceUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.Server.Close)
	return u
}

func (u *egressFaceUpstream) counts() (hits, marked int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits, u.markedIn
}

func (u *egressFaceUpstream) serve(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.hits++
	u.paths = append(u.paths, r.URL.Path)
	if r.Header.Get(egressMarkerHeader) == "1" {
		u.markedIn++
	}
	u.mu.Unlock()

	if r.Header.Get("Upgrade") != "" { // resp-ws 面
		u.serveWS(w, r)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	stream := bytes.Contains(body, []byte(`"stream":true`))
	switch {
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hi"}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"gpt-4o","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-4o","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	case strings.HasSuffix(r.URL.Path, "/messages"):
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `event: message_start`+"\n"+`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":0}}}`+"\n\n")
			fmt.Fprint(w, `event: content_block_delta`+"\n"+`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`+"\n\n")
			fmt.Fprint(w, `event: message_delta`+"\n"+`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`+"\n\n")
			fmt.Fprint(w, `event: message_stop`+"\n"+`data: {"type":"message_stop"}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"gpt-4o","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	case strings.HasSuffix(r.URL.Path, "/responses"):
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `event: response.output_text.delta`+"\n"+`data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\n")
			fmt.Fprint(w, `event: response.completed`+"\n"+`data: {"type":"response.completed","response":{"id":"rsp_1","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`+"\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"rsp_1","object":"response","status":"completed","model":"gpt-4o","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`)
	case strings.Contains(r.URL.Path, "/images/"):
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"created":1750000000,"data":[{"b64_json":"aGVsbG8="}]}`)
	case strings.HasSuffix(r.URL.Path, "/alpha/search"):
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// serveWS 上游 resp-ws：接受升级、回一帧 completed 后正常关闭。
func (u *egressFaceUpstream) serveWS(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); err != nil {
		return
	}
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"rsp_ws_1","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	_ = c.Close(websocket.StatusNormalClosure, "")
}

// newEgressPathProxy 逐面出口覆盖用的网关：与 newTestProxyFormatLogs 同形（单模板/
// 单账号/单组、API key 鉴权），差别只有——**账号是否绑定出口代理**。出口池是
// `scheduler.Config.Egress` 那一个（与 main 同构），所以 `sel.Egress` 就是它解析
// 出来的 client：bound ⇒ 带代理的 client；unbound ⇒ `Pool.Direct()`。
func newEgressPathProxy(t *testing.T, upstream string, formats []domain.RequestFormat, proxyURL string, bound bool) *Proxy {
	t.Helper()
	tpl := &domain.Template{
		ID: 1, Name: "t", BaseURL: upstream,
		CredentialType:   credential.TypeAPIKey,
		SupportedFormats: formats, Models: []string{"gpt-4o"},
	}
	acc := &domain.Account{
		ID: 1, TemplateID: 1, Template: tpl, UpstreamKey: "sk-upstream",
		Enabled: true, LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1, MaxConcurrency: 4,
	}
	pool := egress.NewPool(&http.Client{Transport: http.DefaultTransport})
	if bound {
		spec := specOfProxyURL(t, "http", proxyURL, "", "")
		proxyID := int64(7)
		acc.ProxyID = &proxyID
		acc.Proxy = &domain.Proxy{
			ID: proxyID, Name: "px", Scheme: domain.ProxySchemeHTTP,
			Host: spec.Host, Port: spec.Port, Enabled: true,
		}
	}
	return newEgressAccountProxy(t, map[int64][]*domain.Account{10: {acc}}, scheduler.Config{Egress: pool}, Deps{})
}

func newEgressAccountProxy(t *testing.T, accs map[int64][]*domain.Account, sc scheduler.Config, deps Deps) *Proxy {
	t.Helper()
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
	}
	re := rule.New(rule.Config{}, &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}, nil, testHealthSink, nil)
	require.NoError(t, re.Reload(context.Background()))
	sc.SyncInterval = time.Hour
	sched := scheduler.New(sc, noopLoader{accs: accs}, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	rec := usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, noopLogStore{}, nil)
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": activeKey(1, 1, 10)}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	hc := sc.Egress.Direct().HTTP()
	clients := aiclient.NewFactory(hc, aiclient.Config{UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second})
	errlogW := usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 4096, FlushInterval: time.Hour}, noopErrLogStore{}, nil)
	return New(cfg, sched, rec, clients, auth, nil, nil, errlogW, deps)
}

func installTestEgresses(t *testing.T, p *Proxy) []*egressForwardProxy {
	t.Helper()
	lines := []*egressForwardProxy{newEgressForwardProxy(t), newEgressForwardProxy(t), newEgressForwardProxy(t)}
	var proxies []*domain.Proxy
	for i, line := range lines {
		spec := specOfProxyURL(t, "http", line.URL, "", "")
		proxies = append(proxies, &domain.Proxy{ID: int64(7 + i), Scheme: domain.ProxySchemeHTTP, Host: spec.Host, Port: spec.Port, Enabled: true})
	}
	for _, a := range p.sched.Loader().(noopLoader).accs[10] {
		a.ProxyID, a.Proxy = &proxies[0].ID, proxies[0]
		a.AdditionalProxyIDs, a.AdditionalProxies = []int64{8, 9}, proxies[1:]
	}
	require.NoError(t, p.sched.InvalidateAllSync())
	publishTestRoutes(t, p.sched)
	return lines
}

func TestMultiEgressRRDispatch(t *testing.T) {
	up := newEgressFaceUpstream(t)
	p := newEgressPathProxy(t, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, "", false)
	lines := installTestEgresses(t, p)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIChat}
	in := p.firstRoute(t.Context(), chatReq("ck-1"), rm, "discard", "gpt-4o", 0)
	d := p.admitFirst(&in)
	require.NoError(t, d.err)
	require.NotNil(t, d.sel)
	d.release() // rejected before promotion; neither an attempt nor an egress turn
	for i, want := range [][3]int{{1, 0, 0}, {1, 1, 0}, {1, 1, 1}, {2, 1, 1}} {
		w := postEgressFace(t, p.HandleChat, "/v1/chat/completions", "application/json", []byte(`{"model":"gpt-4o","messages":[]}`))
		require.Equal(t, 200, w.Code)
		require.Equal(t, want, [3]int{len(lines[0].requested()), len(lines[1].requested()), len(lines[2].requested())}, "dispatch %d", i)
	}
	_, ok := d.plan.CurrentAttempt()
	require.False(t, ok)
}

func TestMultiEgressRRPrevious(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRetryFixture(t, roundTripperFuncProxy(func(*http.Request) (*http.Response, error) {
			t.Fatal("reservation must not open a connection")
			return nil, nil
		}), domain.CodexResponsesTransportWS, 1, false)
		a := f.accounts[0]
		a.MaxConcurrency = 2
		a.Proxy = &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7007, Enabled: true}
		a.ProxyID, a.AdditionalProxyIDs = &a.Proxy.ID, []int64{8}
		a.AdditionalProxies = []*domain.Proxy{{ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 7008, Enabled: true}}
		f.reload(t)
		rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: domain.FormatOpenAIResponses}
		r := contResponsesReq(retryRequest)
		ctx := context.WithValue(r.Context(), ctxKeyReqMeta{}, rm)
		in := f.firstRoute(ctx, r, rm, "retry", "gpt-4o", 0)
		d := f.admitFirst(&in)
		require.True(t, f.promoteFirst(&in, &d))
		first := d.sel
		previous := scheduler.DispatchedEgress(&d.plan)
		decision := recoveryDecision{first: recoveryNext, onExhausted: recoveryPrevious, waitBefore: recoveryPrevious}
		first.HandleOrDetached().Release()
		next, attempt, local := f.reserveRetry(ctx, r, &d.plan, &attemptState{}, "gpt-4o", time.Now(), decision, previous)
		require.Nil(t, local)
		require.Nil(t, next, "the second rotating slot maps to a different line")
		require.Zero(t, attempt)
		// The rejected claim consumed exactly one slot turn, not a search for another slot.
		for _, want := range []int64{8, 7} {
			d := f.admitFirst(&in)
			require.True(t, f.promoteFirst(&in, &d))
			require.Equal(t, first.AccountID, d.sel.AccountID)
			require.Equal(t, want, *d.sel.ProxyID)
			d.release()
		}
	})
}

// egressFaceCase 一个出栈面的最小端到端用例：请求经网关 handler，响应经上游替身。
type egressFaceCase struct {
	name string
	// format 本面在网关侧对应的请求格式（日志/计费口径与出栈分支都由它决定）。
	format domain.RequestFormat
	// formats 模板声明支持的格式（**路由面**）：search 有自己的路由桶——它的
	// 模板必须声明 openai-search（`forward_search.go` 的 `selectWithPlan(...,
	// openai-search, ...)`）。nil ⇒ 只声明本面自己的格式。
	formats []domain.RequestFormat
	run     func(t *testing.T, p *Proxy)
}

// postEgressFace 发一个网关请求（带网关 key），返回响应记录器。
func postEgressFace(t *testing.T, handle http.HandlerFunc, path, contentType string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer ck-1")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	handle(rec, req)
	return rec
}

// egressFaceRouteFormat 每面在模板 SupportedFormats 里该怎么声明（nil ⇒ 用本面
// 自己的请求格式）。
func egressFaceRouteFormat(c egressFaceCase, own domain.RequestFormat) []domain.RequestFormat {
	if c.formats != nil {
		return c.formats
	}
	return []domain.RequestFormat{own}
}

// egressFaceCases 逐面覆盖清单（spec §9.3 的七面：chat 流+非流、responses、
// anthropic、images JSON+multipart、search、resp-ws）。每面带上自己的请求格式。
func egressFaceCases() []egressFaceCase {
	return []egressFaceCase{
		{name: "chat_nonstream", format: domain.FormatOpenAIChat, run: func(t *testing.T, p *Proxy) {
			rec := postEgressFace(t, p.HandleChat, "/v1/chat/completions", "application/json",
				[]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.Contains(t, rec.Body.String(), `"content":"hi"`)
		}},
		{name: "chat_stream", format: domain.FormatOpenAIChat, run: func(t *testing.T, p *Proxy) {
			rec := postEgressFace(t, p.HandleChat, "/v1/chat/completions", "application/json",
				[]byte(`{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "data: [DONE]")
		}},
		{name: "responses_nonstream", format: domain.FormatOpenAIResponses, run: func(t *testing.T, p *Proxy) {
			rec := postEgressFace(t, p.HandleResponses, "/v1/responses", "application/json",
				[]byte(`{"model":"gpt-4o","input":"hi"}`))
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.Contains(t, rec.Body.String(), `"rsp_1"`)
		}},
		{name: "anthropic_stream", format: domain.FormatAnthropic, run: func(t *testing.T, p *Proxy) {
			rec := postEgressFace(t, p.HandleAnthropic, "/v1/messages", "application/json",
				[]byte(`{"model":"gpt-4o","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "message_start")
		}},
		{name: "images_json", format: domain.FormatOpenAIImages, run: func(t *testing.T, p *Proxy) {
			rec := postEgressFace(t, p.HandleImagesGenerations, "/v1/images/generations", "application/json",
				[]byte(`{"model":"gpt-4o","prompt":"cat"}`))
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.Contains(t, rec.Body.String(), "b64_json")
		}},
		{name: "images_multipart", format: domain.FormatOpenAIImages, run: func(t *testing.T, p *Proxy) {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			require.NoError(t, mw.WriteField("model", "gpt-4o"))
			require.NoError(t, mw.WriteField("prompt", "make it red"))
			fw, err := mw.CreateFormFile("image", "a.png")
			require.NoError(t, err)
			_, err = fw.Write([]byte("PNG-binary-junk"))
			require.NoError(t, err)
			require.NoError(t, mw.Close())
			rec := postEgressFace(t, p.HandleImagesEdits, "/v1/images/edits", mw.FormDataContentType(), buf.Bytes())
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		}},
		{name: "search", formats: []domain.RequestFormat{domain.FormatOpenAISearch}, run: func(t *testing.T, p *Proxy) {
			rec := postEgressFace(t, p.HandleSearch, "/v1/alpha/search", "application/json",
				[]byte(`{"model":"gpt-4o"}`))
			require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.Contains(t, rec.Body.String(), `"results"`)
		}},
		{name: "responses_ws", format: domain.FormatOpenAIResponsesWS, run: func(t *testing.T, p *Proxy) {
			srv := httptest.NewServer(http.HandlerFunc(p.HandleResponsesWS))
			defer srv.Close()
			c := dialResponsesWS(t, srv)
			defer c.CloseNow()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(`{"model":"gpt-4o","input":"hi"}`)), "首帧必须能发出（上游已建连）")
			typ, frame, err := c.Read(ctx)
			require.NoError(t, err, "网关必须把上游帧透传回来")
			require.Equal(t, websocket.MessageText, typ)
			require.Contains(t, string(frame), "response.completed")
		}},
	}
}

// TestEgressPathsEveryFaceGoesThroughProxy spec §9.3 逐面覆盖：**绑定代理**时上游
// 只见替身注入的标记头；**解绑（Direct）**后标记头消失。每面各一条：chat（流+非流）、
// responses、anthropic、images（JSON+multipart）、search、resp-ws。
//
// 这条用例同时是"接线门"：任何一面忘了把 `sel.Egress.HTTP()`（或 codex 面的
// `sel.Egress`）传下去，bound 子用例就会因为 `mark=0` 失败——而不是静默直连。
func TestEgressPathsEveryFaceGoesThroughProxy(t *testing.T) {
	for _, tc := range egressFaceCases() {
		t.Run(tc.name, func(t *testing.T) {
			formats := egressFaceRouteFormat(tc, tc.format)
			t.Run("bound", func(t *testing.T) {
				up := newEgressFaceUpstream(t)
				px := newEgressForwardProxy(t)
				p := newEgressPathProxy(t, up.URL, formats, px.URL, true)
				tc.run(t, p)
				hits, marked := up.counts()
				require.Equal(t, 1, hits, "上游必须被触达一次")
				require.Equal(t, 1, marked, "绑代理后上游必须看到 %s（出口替身注入）", egressMarkerHeader)
				require.Len(t, px.requested(), 1, "代理替身必须收到本次出栈")
			})
			t.Run("direct", func(t *testing.T) {
				up := newEgressFaceUpstream(t)
				p := newEgressPathProxy(t, up.URL, formats, "", false)
				tc.run(t, p)
				hits, marked := up.counts()
				require.Equal(t, 1, hits, "上游必须被触达一次")
				require.Zero(t, marked, "解绑（Pool.Direct）后标记头必须消失：直连不经过任何代理")
			})
		})
	}
}

// TestEgressPathsSelectionCarriesBinding 面外的装配事实（与逐面用例互补）：
// 绑定与否只体现在 `Selection.Egress` 与 `Selection.ProxyID` 上，热路径不判断。
func TestEgressPathsSelectionCarriesBinding(t *testing.T) {
	up := newEgressFaceUpstream(t)
	px := newEgressForwardProxy(t)

	bound := newEgressPathProxy(t, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, px.URL, true)
	sel, err := bound.sched.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.NoError(t, err)
	defer sel.HandleOrDetached().Release()
	require.NotNil(t, sel.Egress, "出口恒非 nil")
	require.NotEqual(t, (egress.Spec{}), sel.Egress.Spec, "绑定账号的出口带规格")
	require.NotNil(t, sel.ProxyID, "绑定行 id 与出口同源携带（失败日志要用）")
	require.Equal(t, int64(7), *sel.ProxyID)
	require.NotNil(t, sel.Egress.HTTP().Transport, "代理出口必须是自己的 transport（专属连接池）")

	direct := newEgressPathProxy(t, up.URL, []domain.RequestFormat{domain.FormatOpenAIChat}, "", false)
	sel2, err := direct.sched.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.NoError(t, err)
	defer sel2.HandleOrDetached().Release()
	require.Equal(t, (egress.Spec{}), sel2.Egress.Spec, "未绑定 ⇒ 零值规格（直连）")
	require.Nil(t, sel2.ProxyID, "未绑定 ⇒ 无 proxy_id")
}

// HTTP 的标记来自正向代理；加密通道不能加标记，改为每条线各自隧穿到一个本地 TLS 桩。
type egressConnections struct {
	admissionFixture
	lines []*egressForwardProxy
	wires []convUpstream
	aux   []egressFaceUpstream
}

func checkEgressCredentials(t *testing.T, h http.Header, wantAuth string) {
	t.Helper()
	if h.Get("Authorization") != wantAuth || h.Get("Proxy-Authorization") != "" ||
		h.Get("X-Api-Key") != "" || h.Get("X-Goog-Api-Key") != "" || h.Get("Cookie") != "" {
		t.Error("unexpected upstream credentials")
	}
}

func (f *egressConnections) startLines(t *testing.T, up *httptest.Server, n int, serveTLS func(int, http.ResponseWriter, *http.Request)) (*http.Transport, []*domain.Proxy) {
	t.Helper()
	tr := &http.Transport{}
	var proxies []*domain.Proxy
	for i := range n {
		line := newEgressForwardProxy(t)
		line.requireAuth = basicAuthValue("local", "proxy-test")
		name := string(rune('A' + i))
		if up != nil {
			direct := line.rp.Director
			line.rp.Director = func(r *http.Request) {
				direct(r)
				r.Header.Set(egressMarkerHeader, name)
				if r.URL.Host != up.Listener.Addr().String() {
					t.Error("unexpected proxy destination")
					r.URL.Host = up.Listener.Addr().String()
				}
			}
		} else {
			line.tunnelTarget = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serveTLS(i, w, r)
			}))
			t.Cleanup(line.tunnelTarget.Close)
			tr.TLSClientConfig = line.tunnelTarget.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			tr.TLSClientConfig.ServerName = "127.0.0.1"
		}
		f.lines = append(f.lines, line)
		spec := specOfProxyURL(t, "http", line.URL, "local", "proxy-test")
		proxies = append(proxies, &domain.Proxy{
			ID: int64(7 + i), Name: name, Scheme: domain.ProxySchemeHTTP, Enabled: true,
			Host: spec.Host, Port: spec.Port, Username: spec.Username, Password: spec.Password,
		})
	}
	// 使用真 Transport（Pool.For 在克隆上安装代理）；直连/漏接线不得触达外网。
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		for _, line := range f.lines {
			if addr == line.Listener.Addr().String() {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}
		}
		t.Error("attempted direct dial")
		return nil, fmt.Errorf("not a local test proxy")
	}
	return tr, proxies
}

func bindEgressLines(a *domain.Account, proxies []*domain.Proxy) {
	a.Proxy, a.ProxyID = proxies[0], &proxies[0].ID
	a.AdditionalProxies = proxies[1:]
	for _, proxy := range proxies[1:] {
		a.AdditionalProxyIDs = append(a.AdditionalProxyIDs, proxy.ID)
	}
}

func newEgressConnections(t *testing.T, typ credential.Type, up *httptest.Server, slots, n int, bill *BillingHooks) *egressConnections {
	t.Helper()
	f := &egressConnections{wires: make([]convUpstream, n), aux: make([]egressFaceUpstream, n)}
	tr, proxies := f.startLines(t, up, n, func(i int, w http.ResponseWriter, r *http.Request) {
		checkEgressCredentials(t, r.Header, "Bearer sk-upstream")
		if strings.HasSuffix(r.URL.Path, "/responses") {
			f.wires[i].serve(w, r)
		} else {
			f.aux[i].serve(w, r)
		}
	})
	var ext *domain.AccountExt
	switch typ {
	case credential.TypeCodexOAuth:
		codexRefreshMock(t, http.StatusBadRequest, `{}`)
		ext = codexOAuthExt(1, "sk-upstream", "local-rt")
	case credential.TypeCodexPAT:
		ext = codexPATExt(1, "sk-upstream")
	case credential.TypeSIWC:
		ext = siwcGuardExt(1, "sk-upstream", "local-rt")
		// SIWC 刷新另走 DefaultClient，也只能访问本地桩。
		prev := http.DefaultClient.Transport
		http.DefaultClient.Transport = roundTripperFuncProxy(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() != "127.0.0.1" {
				return nil, fmt.Errorf("unexpected non-local request")
			}
			return http.DefaultTransport.RoundTrip(req)
		})
		t.Cleanup(func() { http.DefaultClient.Transport = prev })
	}
	prevRT, prevBook := testEgressRoundTripper, testConversations
	defer func() { testEgressRoundTripper, testConversations = prevRT, prevBook }()
	testEgressRoundTripper = tr
	if ext != nil {
		ext.CodexIdentity = &domain.CodexIdentity{InstallationID: convInstallation(1)}
		testConversations = newMiniredisBook(t, miniredis.RunT(t))
	}
	p, _, accs := newTestCodexRespProxyAccs(t, typ, map[int64]*domain.AccountExt{1: ext}, "", nil, bill, &f.logs,
		withCodexIdentitySlots(slots), func(tpl *domain.Template, a *domain.Account, _ *scheduler.Config) {
			bindEgressLines(a, proxies)
			if up != nil {
				tpl.BaseURL, a.UpstreamKey = up.URL, "sk-upstream"
				if typ == credential.TypeAPIKey {
					tpl.SupportedFormats = append(tpl.SupportedFormats, domain.FormatOpenAIChat)
				}
			} else {
				tpl.CodexResponsesTransport = domain.CodexResponsesTransportWS
				tpl.SupportedFormats = append(tpl.SupportedFormats, domain.FormatOpenAIResponsesWS)
			}
		})
	f.observeConnections(t, p, accs)
	return f
}

func (f *egressConnections) observeConnections(t *testing.T, p *Proxy, accs map[int64][]*domain.Account) {
	t.Helper()
	f.Proxy, f.accounts = p, accs[10]
	f.reload(t)
	for _, line := range f.lines {
		require.Zero(t, line.dials.Load(), "snapshot load must not open sockets")
	}
	// 在 httptest.Server.Close 之前删除最后一个引用，等代理观察到所有 TCP 连接关闭。
	t.Cleanup(func() {
		delete(accs, 10)
		f.reload(t)
		for i, n := range f.dials() {
			for range n {
				select {
				case <-f.lines[i].closed:
				case <-time.After(5 * time.Second):
					t.Fatalf("line %d: connection not reclaimed", i)
				}
			}
		}
		t.Logf("first-hop dials and closes: %v", f.dials())
	})
}

// 只用 PublishDecisionForTest 的同步编译屏障：删除不存在的零路由，保留真实编译结果。
// publishTestRoutes 手填 Primary 时不经 filterCandidates，会把全停用账号塞回决策。
func (f *egressConnections) reload(t *testing.T) {
	t.Helper()
	require.NoError(t, f.sched.InvalidateAllSync())
	f.sched.PublishDecisionForTest(scheduler.RouteRef{}, nil)
}

func (f *egressConnections) dials() []int {
	var counts []int
	for _, line := range f.lines {
		counts = append(counts, int(line.dials.Load()))
	}
	return counts
}

func TestMultiEgressCodexDelayedPrepare(t *testing.T) {
	testCodexDelayedPrepare(t, false)
}

func TestMultiEgressCodexSharedDelayedPrepare(t *testing.T) {
	testCodexDelayedPrepare(t, true)
}

func testCodexDelayedPrepare(t *testing.T, shared bool) {
	t.Helper()
	f := newEgressConnections(t, credential.TypeCodexPAT, nil, 1, 2, nil)
	x := f.accounts[0]
	if shared {
		// Y 只在另一组，始终启用相同规格的别名；停用 X 的 A 不会摘掉物理池。
		alias := *x.Proxy
		alias.ID = 17
		y := *x
		y.ID, y.Ext = 2, codexPATExt(2, "pat-y")
		y.Proxy, y.ProxyID = &alias, &alias.ID
		y.AdditionalProxies, y.AdditionalProxyIDs = nil, nil
		accs := f.sched.Loader().(noopLoader).accs
		accs[11] = []*domain.Account{&y}
		t.Cleanup(func() { delete(accs, 11) })
		f.reload(t)
	}
	const body = `{"model":"gpt-4o","input":"hi"}`
	sel, err := f.sched.Select(10, domain.FormatOpenAIResponses, "gpt-4o")
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, &x.Proxy.ID, sel.ProxyID)
	// A is withdrawn and restored at the same K between reservation and first Prepare.
	for _, enabled := range []bool{false, true} {
		changed := *x.Proxy
		changed.Enabled = enabled
		x.Proxy = &changed
		f.reload(t)
		if shared {
			require.False(t, sel.Egress.Detached())
		} else {
			require.True(t, sel.Egress.Detached())
		}
	}
	cred := sel.Handle.Credential()
	require.Equal(t, x.IdentityRevision, cred.IdentityRevision)
	require.NotZero(t, cred.ResourceGeneration)
	prep, call, err := f.codexRequestPrep(t.Context(), sel, &cred, []byte(body))
	require.NoError(t, err)
	_, err = f.codex.ResponsesCall(t.Context(), prep, sel.Egress, call, sel.CodexResponsesTransport)
	require.NoError(t, err)
	sel.Handle.Release()
	require.Equal(t, []int{1, 0}, f.dials())
	for range 2 {
		code, _ := postConv(t, f.Proxy, "ck-1", body, nil)
		require.Equal(t, http.StatusOK, code)
		require.Equal(t, []int{2, 0}, f.dials()) // old A + one fresh A for two valid turns
	}
}

func TestMultiEgressConnections(t *testing.T) {
	t.Run("bps", testBPSConnections)
	for _, typ := range []credential.Type{credential.TypeAPIKey, credential.TypeCustom, credential.TypeResponsesSpecial} {
		t.Run(string(typ), func(t *testing.T) {
			var face egressFaceUpstream
			var hits []string
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checkEgressCredentials(t, r.Header, "Bearer sk-upstream")
				face.mu.Lock()
				hits = append(hits, r.Header.Get(egressMarkerHeader))
				face.mu.Unlock()
				face.serve(w, r)
			}))
			t.Cleanup(up.Close)
			f := newEgressConnections(t, typ, up, 1, 2, nil)
			for i := range 4 {
				if i == 1 { // 同规格换行 ID，复用旧连接且不能重置轮询游标。
					a := f.accounts[0]
					alias := *a.Proxy
					alias.ID = 17
					a.Proxy, a.ProxyID = &alias, &alias.ID
					f.reload(t)
				}
				code, out := postConv(t, f.Proxy, "ck-1", `{"model":"gpt-4o","input":"hi"}`, map[string]string{
					"X-Api-Key": "ck-1", "X-Goog-Api-Key": "ck-1", "Cookie": "client=only",
				})
				require.Equal(t, 200, code)
				require.Contains(t, out, `"rsp_1"`)
			}
			dials := f.dials()
			face.mu.Lock()
			defer face.mu.Unlock()
			require.Equal(t, []string{"A", "B", "A", "B"}, hits)
			require.Equal(t, []int{1, 1}, dials)
		})
	}
	t.Run("custom/gemini-and-conversion", func(t *testing.T) {
		g := &geminiNativeUpstream{reply: []byte(geminiNativeReply)}
		up := g.srv(t)
		t.Cleanup(up.Close)
		f := newEgressConnections(t, credential.TypeCustom, up, 1, 2, nil)
		tpl := f.accounts[0].Template
		tpl.SupportedFormats = []domain.RequestFormat{domain.FormatGemini}
		tpl.Upstream = domain.NewTemplateUpstream(map[string]string{"gemini": "local/models/{model}:{action}"}, nil)
		f.reload(t)
		f.key("ck-1", 1, domain.ProtocolConvertChatToGemini)
		r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gpt-4o:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		r.Header.Set("X-Goog-Api-Key", "ck-1")
		w := httptest.NewRecorder()
		AIRouter(f.Proxy).ServeHTTP(w, r)
		require.Equal(t, 200, w.Code)
		require.Equal(t, geminiNativeReply, w.Body.String())
		for i, want := range []string{"A", "B"} {
			if i == 1 {
				w = chatOnce(f.Proxy, "ck-1")
				require.Equal(t, 200, w.Code)
				require.Equal(t, "hi", gjson.GetBytes(w.Body.Bytes(), "choices.0.message.content").String())
			}
			path, query, h, _ := g.captured(t)
			require.Equal(t, "/local/models/gpt-4o:generateContent", path)
			require.Empty(t, query)
			require.Equal(t, want, h.Get(egressMarkerHeader))
			require.True(t, h.Get("Authorization") == "" && h.Get("Proxy-Authorization") == "" && h.Get("X-Goog-Api-Key") == "sk-upstream")
		}
		require.Equal(t, []int{1, 1}, f.dials())
	})
	t.Run("api_key/sse-reload", func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		var face egressFaceUpstream
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(egressMarkerHeader) != "A" {
				face.serve(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"first on A"}`+"\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"last-on-A","status":"completed","usage":{"input_tokens":3,"output_tokens":5}}}`+"\n\n")
		}))
		t.Cleanup(up.Close)
		f := newEgressConnections(t, credential.TypeAPIKey, up, 2, 2, nil)
		gw := httptest.NewServer(http.HandlerFunc(f.HandleResponses))
		t.Cleanup(gw.Close)
		defer unblock()
		stream := postResponses(t, gw, convNewTurn1)
		defer stream.Body.Close()
		require.Equal(t, 200, stream.StatusCode)
		require.Contains(t, readSSEFrames(t, stream.Body, 1)[0], "first on A")
		f.accounts[0].Proxy.Enabled = false
		f.reload(t)
		for range 2 {
			code, out := postConv(t, f.Proxy, "ck-1", `{"model":"gpt-4o","input":"next"}`, nil)
			require.Equal(t, 200, code)
			require.Contains(t, out, "rsp_1")
		}
		unblock()
		body, err := io.ReadAll(stream.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), "last-on-A")
		f.accounts[0].AdditionalProxies[0].Enabled = false
		f.reload(t)
		code, _ := postConv(t, f.Proxy, "ck-1", `{"model":"gpt-4o","input":"blocked"}`, nil)
		require.Equal(t, 429, code, "both lines disabled: no direct fallback")
		require.Len(t, f.lines[0].requested(), 1)
		require.Len(t, f.lines[1].requested(), 2)
		require.Equal(t, []int{1, 1}, f.dials())
	})
	for _, typ := range []credential.Type{credential.TypeCodexOAuth, credential.TypeCodexPAT} {
		t.Run(string(typ), func(t *testing.T) {
			// 槽位只有 0（A）。同一个对话（B）换 Session-Id 也不能跟着亲和头走。
			f := newEgressConnections(t, typ, nil, 1, 2, nil)
			const thread = "book-test-3"
			for i, body := range []string{convNewTurn1, convNewTurn2} {
				for line, hdr := range []map[string]string{nil, {"Thread-Id": thread, "Session-Id": fmt.Sprintf("slot%d", i)}} {
					code, out := postConv(t, f.Proxy, "ck-1", body, hdr)
					require.Equal(t, http.StatusOK, code)
					require.Contains(t, out, "response.completed")
					require.Equal(t, 1, f.wires[line].n(), "selected line must own the connection")
				}
			}
			require.EqualValues(t, 1, f.conversations.Stats().ConvOpens)
			var threads []string
			for i, line := range f.lines {
				require.Equal(t, []string{"CONNECT chatgpt.com:443"}, line.requested())
				require.Equal(t, 1, f.wires[i].n())
				wire := f.wires[i].wire(t, 0)
				require.True(t, wire.ws)
				require.Equal(t, 3, len(wire.frames), "one prewarm followed by two turns")
				require.True(t, isPrewarmFrame(wire.frames[0]))
				require.False(t, isPrewarmFrame(wire.frames[1]) || isPrewarmFrame(wire.frames[2]))
				id := wire.identity(1).metaThread
				require.True(t, isUUIDv7(id) && id == wire.identity(2).metaThread)
				threads = append(threads, id)
			}
			require.True(t, threads[0] != threads[1])
			require.Equal(t, []int{1, 1}, f.dials())
		})
		t.Run(string(typ)+"/images-search", func(t *testing.T) {
			f := newEgressConnections(t, typ, nil, 1, 2, nil)
			f.accounts[0].Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIImages, domain.FormatOpenAISearch}
			f.reload(t)
			for range 2 {
				for _, c := range egressFaceCases() {
					if c.name == "images_json" || c.name == "search" {
						c.run(t, f.Proxy)
					}
				}
			}
			for i, path := range []string{"/backend-api/codex/images/generations", "/backend-api/codex/alpha/search"} {
				f.aux[i].mu.Lock()
				paths := append([]string(nil), f.aux[i].paths...)
				f.aux[i].mu.Unlock()
				require.Equal(t, []string{path, path}, paths)
			}
			require.Equal(t, []int{1, 1}, f.dials())
		})
	}
	t.Run("siwc/slots", func(t *testing.T) {
		// 各连接第一次 create 都无亲和、无前驱。槽位游标从 1 起，不能当静态 RR。
		for _, tc := range []struct {
			slots int
			lines []int
		}{{1, []int{0, 0}}, {6, []int{1, 2, 0, 1, 2, 0}}} {
			f := newEgressConnections(t, credential.TypeSIWC, nil, tc.slots, 3, nil)
			var counts [3]int
			for _, i := range tc.lines {
				wsConvSession(t, f.Proxy, nil, convWSFrame1)
				counts[i]++
				require.Equal(t, counts[i], f.wires[i].n())
			}
			require.Equal(t, counts[:], f.dials())
		}
	})
	t.Run("siwc", func(t *testing.T) {
		f := newEgressConnections(t, credential.TypeSIWC, nil, 6, 3, nil)
		// 槽位 5 → C；相同亲和并发顺延到 0 → A，不能再按原始哈希选 C。
		const first = `{"type":"response.create","model":"gpt-4o","prompt_cache_key":"slot0","input":"one"}`
		require.EqualValues(t, 5, scheduler.CacheAffinityHash("slot0")%6)
		c, done := f.openWS(t, first)
		completed := func() string {
			t.Helper()
			for {
				event := gjson.ParseBytes(readResponsesWSFrame(t, c))
				require.NotEqual(t, "error", event.Get("type").String())
				if event.Get("type").String() == "response.completed" {
					return event.Get("response.id").String()
				}
			}
		}
		prev := completed()
		require.NotEmpty(t, prev)
		require.Equal(t, 1, f.wires[2].n())
		wsConvSession(t, f.Proxy, nil, first)
		require.Equal(t, 1, f.wires[0].n())
		f.accounts[0].AdditionalProxies[1].Enabled = false
		f.reload(t)
		require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(`{"type":"response.create","model":"gpt-4o","previous_response_id":"`+prev+`","input":"two"}`)))
		require.NotEqual(t, prev, completed())
		require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
		waitAdmissionWSDone(t, done)
		wire := f.wires[2].wire(t, 0)
		require.Equal(t, 2, len(wire.frames))
		require.Equal(t, prev, gjson.GetBytes(wire.frames[1], "previous_response_id").String())
		wsConvSession(t, f.Proxy, nil, first)
		require.Equal(t, 2, f.wires[0].n(), "disabled C falls through to A even after slot 5 is free")
		require.Zero(t, f.conversations.Stats().ConvOpens)
		require.Equal(t, []int{2, 0, 1}, f.dials())
	})
}

func TestMultiEgressAccountLimits(t *testing.T) {
	var active, peak atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var face egressFaceUpstream
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		if n > peak.Load() {
			peak.Store(n)
		}
		if r.Header.Get(egressMarkerHeader) == "A" {
			close(started)
			<-release
		}
		face.serve(w, r)
	}))
	t.Cleanup(up.Close)
	defer unblock()
	bill := &BillingHooks{
		Resolver: &fakePriceLookup{
			entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
			variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()},
		},
		Balances: billing.NewBalances(fakeBalanceLoader{}, nil),
	}
	f := newEgressConnections(t, credential.TypeAPIKey, up, 1, 2, bill)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- chatOnce(f.Proxy, "ck-1") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first request not dispatched")
	}
	require.Equal(t, 429, chatOnce(f.Proxy, "ck-1").Code)
	require.Zero(t, f.rec.Pending())
	unblock()
	require.Equal(t, 200, (<-done).Code)
	require.Equal(t, 200, chatOnce(f.Proxy, "ck-1").Code)
	require.EqualValues(t, 1, peak.Load())
	require.Equal(t, 2, f.rec.Pending())
	require.NoError(t, f.rec.Close(t.Context()))
	waitStoreLogs(t, &f.logs, 3)
	rows := storeRows(&f.logs)
	require.Len(t, rows, 3)
	var costs [][2]int64
	ids := make(map[string]bool)
	for _, row := range rows {
		require.False(t, ids[row.RequestID], "each request has exactly one row")
		ids[row.RequestID] = true
		costs = append(costs, [2]int64{int64(row.StatusCode), row.Cost})
	}
	require.ElementsMatch(t, [][2]int64{{429, 0}, {200, 90}, {200, 90}}, costs)
	for _, line := range f.lines {
		require.Len(t, line.requested(), 1)
	}
	require.Equal(t, []int{1, 1}, f.dials())
}
