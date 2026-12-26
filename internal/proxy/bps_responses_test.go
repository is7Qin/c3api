// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"fmt"
	"go/ast"
	"go/types"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func newBPSConnections(t *testing.T, n int, transport domain.CodexResponsesTransport, tagged bool) (*egressConnections, *atomic.Int32) {
	t.Helper()
	id, token, refresh := "upstream-bps", preDeliveryBPSJWT("upstream-bps"), "rt-bps"
	f := &egressConnections{}
	var upgrades atomic.Int32
	tr, proxies := f.startLines(t, nil, n, func(i int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			checkEgressCredentials(t, r.Header, "Bearer "+token)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `event: response.completed`+"\n"+`data: {"type":"response.completed","response":{"id":"line-%c","status":"completed","output":[]}}`+"\n\n", 'A'+i)
			return
		}
		checkEgressCredentials(t, r.Header, "")
		if !strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), "openai-bearer."+token) {
			t.Error("missing BPS websocket credential")
		}
		// A marked response identifies both the actual socket and the turn on it.
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"responses"}, OriginPatterns: []string{"bps.openai.com"}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		conn := upgrades.Add(1)
		for turn := 1; ; turn++ {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var tag string
			if tagged {
				tag = fmt.Sprintf(`"basispoints_request_id":%q,`, gjson.GetBytes(data, "basispoints_request_id").String())
			}
			frame := fmt.Sprintf(`{"type":"response.completed",%s"basispoints_replay_cursor":0,"response":{"id":"socket-%d-turn-%d","status":"completed","output":[]}}`, tag, conn, turn)
			if c.Write(r.Context(), websocket.MessageText, []byte(frame)) != nil {
				return
			}
		}
	})
	tpl, acc := preDeliveryBPSAccount(20, &domain.AccountExt{
		AccountID: 20, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON),
		CodexAccountID: &id, CodexOAuthToken: &token, CodexOAuthRefreshToken: &refresh,
	})
	tpl.CodexResponsesTransport = transport
	bindEgressLines(acc, proxies)
	accs := map[int64][]*domain.Account{10: {acc}}
	pool := testEgressPool(tr)
	table := sdkbridge.NewBPSClientTable(pool)
	_, rdb := newTestGateRedis(t)
	bps := sdkbridge.NewBPSWithTable(rdb, table, nil)
	t.Cleanup(func() { require.NoError(t, bps.Close()) })
	p := newEgressAccountProxy(t, accs, scheduler.Config{Egress: pool, ClientResources: table}, Deps{BPS: bps})
	f.observeConnections(t, p, accs)
	return f, &upgrades
}

func testBPSConnections(t *testing.T) {
	const body = `{"model":"gpt-4o","input":"hi"}`
	const connect = "CONNECT bps.openai.com:443"
	headers := map[string]string{"X-Api-Key": "ck-1", "X-Goog-Api-Key": "ck-1", "Cookie": "client=only"}
	t.Run("http", func(t *testing.T) {
		f, upgrades := newBPSConnections(t, 2, domain.CodexResponsesTransportHTTP, false)
		var hits []string
		for range 3 {
			code, out := postConv(t, f.Proxy, "ck-1", body, headers)
			require.Equal(t, http.StatusOK, code)
			hits = append(hits, gjson.Get(out, "id").String())
		}
		require.Equal(t, []string{"line-A", "line-B", "line-A"}, hits)
		require.Zero(t, upgrades.Load())
		require.Equal(t, []int{1, 1}, f.dials())
		for _, line := range f.lines {
			require.Equal(t, []string{connect}, line.requested())
		}
	})
	// Same client key and thread on B; only upstream turn attribution changes.
	headers["Thread-Id"] = "a"
	for _, tc := range []struct {
		name   string
		tagged bool
		want   int
		second string
	}{
		{"tagged", true, 1, "socket-1-turn-2"},
		{"untagged", false, 2, "socket-2-turn-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, upgrades := newBPSConnections(t, 2, domain.CodexResponsesTransportWS, tc.tagged)
			for _, want := range []string{"socket-1-turn-1", tc.second} {
				code, out := postConv(t, f.Proxy, "ck-1", body, headers)
				require.Equal(t, http.StatusOK, code)
				require.Equal(t, want, gjson.Get(out, "id").String())
			}
			require.EqualValues(t, tc.want, upgrades.Load())
			require.Equal(t, []int{0, tc.want}, f.dials())
			requests := f.lines[1].requested()
			require.Len(t, requests, tc.want)
			for _, req := range requests {
				require.Equal(t, connect, req)
			}
		})
	}
}

func TestBPSReuseHTTPToWS(t *testing.T) {
	f, upgrades := newBPSConnections(t, 1, domain.CodexResponsesTransportWS, true)
	p := f.Proxy
	meta := activeKey(1, 1, 10)
	meta.ServiceTierForce = domain.ServiceTierForce{"priority": {"gpt-4o"}}.Compile()
	p.auth.Upsert("ck-1", meta) // force a wire rewrite after scanning the original IDs
	meta.KeyID++
	p.auth.Upsert("ck-2", meta)

	for _, tc := range []struct {
		key    string
		stream bool
		fields string
		want   string
	}{
		{"ck-1", true, "", "socket-1-turn-1"}, // the first borrow is unkeyed
		{"ck-1", false, "", "socket-2-turn-1"},
		{"ck-1", true, `,"prompt_cache_key":"public"`, "socket-3-turn-1"},
		{"ck-1", false, `,"prompt_cache_key":"public"`, "socket-4-turn-1"},
		{"ck-1", true, `,"prompt_cache_key":"public","conversation_id":"a"`, "socket-5-turn-1"},
		{"ck-1", false, `,"prompt_cache_key":"other","conversation_id":"a"`, "socket-5-turn-2"},
		{"ck-1", false, `,"prompt_cache_key":"public","conversation_id":"b"`, "socket-6-turn-1"},
		{"ck-1", true, `,"conversation_id":"a"`, "socket-5-turn-3"},
		{"ck-2", false, `,"conversation_id":"a"`, "socket-7-turn-1"},
		{"ck-1", false, `,"conversation_id":"b"`, "socket-8-turn-1"}, // third idle key evicted b
		{"ck-1", true, `,"conversation\u005fid":"x","session_id":"shared"`, "socket-9-turn-1"},
		{"ck-1", false, `,"conversation\u005fid":"y","session_id":"shared"`, "socket-10-turn-1"},
		{"ck-1", false, `,"conversation_id":"x"`, "socket-9-turn-2"},
		{"ck-1", true, `,"conversation\u005fid":"x"`, "socket-9-turn-3"},
		{"ck-1", true, `,"conversation\u005fid":"x","conversation_id":"y"`, "socket-11-turn-1"},
		{"ck-1", false, `,"conversation\u005fid":"x","conversation_id":"y"`, "socket-12-turn-1"},
	} {
		r := contResponsesReq(fmt.Sprintf(`{"model":"gpt-4o","stream":%t,"input":"hi"%s}`, tc.stream, tc.fields))
		r.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		p.HandleResponses(w, r)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), tc.want)
		if tc.stream {
			require.Contains(t, w.Body.String(), "event: response.completed")
		}
	}
	require.EqualValues(t, 12, upgrades.Load())
}

func TestBPSStreamPostOpenReplay(t *testing.T) {
	for _, tc := range []struct {
		mode                       string
		status, upstream, upgrades int
	}{
		{"late", 502, 502, 1},
		{"current", 200, 503, 2},
		{"incomplete", 502, 0, 1},
		{"heartbeat", 200, 0, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			w := &gateWriter{header: http.Header{}, first: make(chan struct{}), release: make(chan struct{})}
			close(w.release)
			var upgrades, secondWrites atomic.Int32
			f := &egressConnections{}
			tr, proxies := f.startLines(t, nil, 2, func(_ int, rw http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(rw, r, &websocket.AcceptOptions{Subprotocols: []string{"responses"}, OriginPatterns: []string{"bps.openai.com"}})
				if err != nil {
					return
				}
				defer c.CloseNow()
				socket := upgrades.Add(1)
				_, data, err := c.Read(ctx)
				if err != nil {
					return
				}
				first := gjson.GetBytes(data, "basispoints_request_id").String()
				done := fmt.Sprintf(`{"type":"response.completed","basispoints_request_id":%q,"basispoints_replay_cursor":0,"response":{"id":"socket-%d","status":"completed","output":[]}}`, first, socket)
				if c.Write(ctx, websocket.MessageText, []byte(done)) != nil {
					return
				}
				_, data, err = c.Read(ctx) // The second turn has actually been dispatched.
				second := gjson.GetBytes(data, "basispoints_request_id").String()
				if err != nil || first == "" || second == "" || second == first {
					return
				}
				secondWrites.Add(1)
				switch tc.mode {
				case "heartbeat":
					select {
					case <-w.first:
					case <-ctx.Done():
					}
					return
				case "incomplete":
					return
				case "late":
					second = first
				}
				_ = c.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"type":"basispoints.response.server_draining","basispoints_request_id":%q}`, second))
			})
			accs := map[int64][]*domain.Account{}
			for i := range proxies {
				id, name, refresh := int64(20+i), fmt.Sprintf("upstream-%d", i), "rt-bps"
				token := preDeliveryBPSJWT(name)
				tpl, a := preDeliveryBPSAccount(id, &domain.AccountExt{AccountID: id, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON), CodexAccountID: &name, CodexOAuthToken: &token, CodexOAuthRefreshToken: &refresh})
				tpl.CodexResponsesTransport = domain.CodexResponsesTransportWS
				bindEgressLines(a, proxies[i:i+1])
				accs[10] = append(accs[10], a)
			}
			pool := testEgressPool(tr)
			table := sdkbridge.NewBPSClientTable(pool)
			_, rdb := newTestGateRedis(t)
			bps := sdkbridge.NewBPSWithTable(rdb, table, nil)
			t.Cleanup(func() { require.NoError(t, bps.Close()) })
			p := newEgressAccountProxy(t, accs, scheduler.Config{Egress: pool, ClientResources: table}, Deps{BPS: bps})
			f.observeConnections(t, p, accs)
			code, out := postConv(t, p, "ck-1", `{"model":"gpt-4o","input":"hi"}`, map[string]string{"Thread-Id": "a"})
			require.Equal(t, 200, code)
			require.Contains(t, out, "socket-1")
			if tc.mode == "heartbeat" {
				p.cfg.StreamKeepaliveInterval = time.Millisecond
			}
			sink := &captureAttemptSink{}
			p.SetAttemptLogs(sink)
			r := contResponsesReq(`{"model":"gpt-4o","stream":true,"input":"hi"}`).WithContext(ctx)
			r.Header.Set("Thread-Id", "a")
			r.Header.Set("Authorization", "Bearer ck-1")
			p.HandleResponses(w, r)
			require.NoError(t, ctx.Err())
			require.EqualValues(t, 1, secondWrites.Load())
			rows := sink.snapshot()
			require.Len(t, rows, 1)
			require.Equal(t, tc.upstream, rows[0].StatusCode)
			require.EqualValues(t, tc.upgrades, upgrades.Load())
			require.Equal(t, tc.status, w.status)
			if tc.mode == "heartbeat" {
				require.Contains(t, w.body.String(), "event: response.failed")
			}
			if tc.mode == "current" {
				require.Contains(t, w.body.String(), "socket-2")
			}
		})
	}
}

func TestBPSDeadlineDisposition(t *testing.T) {
	// A typed pre-write failure is not an unknown deadline, even on WS.
	transportErr := sdkbridge.BPSFailure{Kind: sdkbridge.BPSFailureTransport, Err: context.DeadlineExceeded}
	require.Equal(t, sdkbridge.RetryAdvice{}, bpsDeadlineAdvice(transportErr))

	for _, tc := range []struct {
		phase     string
		transport sdkbridge.BPSTransport
		attempts  int
	}{
		{"aggregate", sdkbridge.BPSTransportWS, 1},
		{"aggregate", sdkbridge.BPSTransportHTTP, 2},
		{"read", sdkbridge.BPSTransportWS, 1},
		{"read", sdkbridge.BPSTransportHTTP, 2},
		{"open", sdkbridge.BPSTransportWS, 2},
		{"refusal", sdkbridge.BPSTransportWS, 2},
		{"canceled", sdkbridge.BPSTransportWS, 1},
	} {
		t.Run(tc.transport.String()+" "+tc.phase, func(t *testing.T) {
			// The two candidates exercise the real reservation gate without sending anything.
			sink := &captureAttemptSink{}
			p, usageStore, errStore := attemptLogProxy(t, "http://127.0.0.1", 2, sink)
			p.cfg.FailoverAttempts = 2
			rec, tap := wireObserverHarness(t, p)
			sel, plan, attempt, err := p.selectWithPlan(10, domain.FormatOpenAIChat, "gpt-4o",
				scheduler.AttemptPlanIdentity{RequestID: "bps-deadline", UserID: 1}, scheduler.Execution{})
			require.NoError(t, err)
			parent, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			r := httptest.NewRequestWithContext(parent, http.MethodPost, "/v1/responses", nil)
			w := httptest.NewRecorder()
			past := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
			child, cancel := context.WithDeadlineCause(parent, past, errGatewayUpstreamTimeout)
			defer cancel()
			require.NoError(t, parent.Err())
			ws := tc.transport == sdkbridge.BPSTransportWS
			var code int
			var handled bool
			wantCode, wantType, wantCommit := 0, domain.ErrTimeout, CommitNotSent
			switch tc.phase {
			case "open":
				code, _, handled, err = p.bpsHTTPError(child, w, "bps-deadline", 10, time.Now(), sel, "gpt-4o", child.Err(), nil)
			case "read":
				err = withBPSReadVeto(markGatewayBudget(child, child.Err()), ws)
			default:
				cause := fmt.Errorf("aggregate: %w", child.Err())
				if tc.phase == "refusal" {
					cause = fmt.Errorf("drain: %w: %w", bpsTestStatusError(http.StatusServiceUnavailable), cause)
					wantCode, wantType, wantCommit = http.StatusServiceUnavailable, domain.Err5xx, CommitUpstreamResponded
				}
				code, _, handled, err = p.bpsHTTPError(child, w, "bps-deadline", 10, time.Now(), sel, "gpt-4o", cause, nil)
				err = withBPSReadVeto(err, ws)
			}
			require.False(t, handled)
			require.Equal(t, wantCode, code)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, err, errGatewayUpstreamTimeout)
			if tc.phase == "canceled" {
				disconnect()
				wantCode, wantType = statusClientClosedRequest, domain.ErrAbort
			}
			p.failoverLoopWithPlan(r.Context(), w, r, domain.FormatOpenAIChat, "bps-deadline", 10, time.Now(), "gpt-4o", nil,
				sel, plan, attempt, attemptState{}, fatalPipelineAttempt{code: code, err: err}, &httpSink{}, false)
			used, failed := drainSurface(t, p, usageStore, errStore)
			require.Empty(t, used)
			require.Len(t, failed, 1)
			require.Equal(t, wantType, failed[0].ErrorType)
			require.Equal(t, wantCode, failed[0].StatusCode)
			attempts, obs, rows := sink.snapshot(), tap.snapshot(), collectFlowRows(rec)
			require.Equal(t, tc.attempts, len(attempts), "dispatch count")
			if veto, ok := err.(*attemptRetryFailure); tc.attempts == 1 {
				require.True(t, ok)
				require.Equal(t, sdkbridge.RetryAdvice{Forbidden: true}, veto.advice)
			} else {
				require.False(t, ok)
			}
			require.Len(t, obs, tc.attempts)
			require.Len(t, rows, tc.attempts)
			for i, o := range obs {
				require.Equal(t, string(wantType), attempts[i].ErrorType)
				require.NoError(t, o.Validate())
				require.True(t, o.IsDispatched())
				require.Equal(t, wantCommit, o.Commit)
				require.EqualValues(t, code, o.HTTPStatus)
				if tc.phase == "canceled" {
					require.Equal(t, ResultClientCancel, o.Result)
				} else {
					require.False(t, o.Terminal)
					require.Equal(t, ResultFailed, o.Result)
				}
				require.Equal(t, i == tc.attempts-1, rows[i].IsTerminal)
			}
			require.Zero(t, rec.GlobalInflight())
			require.Zero(t, rejectedOf(NewDispatchObserverStats(p)))
			for _, id := range []int64{1, 2} {
				ri, ok := p.sched.Runtime(id)
				require.True(t, ok)
				require.Zero(t, ri.Concurrency)
			}
		})
	}
}

// The scheduler test supplies a precomputed error. Guard the caller's actual
// returns too: the loop unwraps preDeliveryFailure before reading retry advice.
func TestBPSDeadlineDispositionHandoffs(t *testing.T) {
	_, file := parseProxyFile(t, "caller_responses.go")
	const ws = "prepared.Transport() == sdkbridge.BPSTransportWS"
	const read = "withBPSReadVeto(markGatewayBudget(ctx, err), bpsWSRead)"
	var got []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "callWithDelivery" {
			continue
		}
		for node := range ast.Preorder(fn.Body) {
			switch s := node.(type) {
			case *ast.AssignStmt:
				if len(s.Lhs) == 1 && isPkgIdent(s.Lhs[0], "bpsWSRead") {
					got = append(got, "bpsWSRead = "+types.ExprString(s.Rhs[0]))
				}
			case *ast.ReturnStmt:
				if len(s.Results) != 4 || countFuncCalls(s.Results[3], "withBPSReadVeto") == 0 {
					continue
				}
				site, cause := types.ExprString(s.Results[0]), s.Results[3]
				if wrap, ok := cause.(*ast.CompositeLit); ok && isPkgIdent(wrap.Type, "preDeliveryFailure") {
					for _, field := range wrap.Elts {
						if kv, ok := field.(*ast.KeyValueExpr); ok && isPkgIdent(kv.Key, "err") {
							site, cause = "preDeliveryFailure.err", kv.Value
						}
					}
				}
				got = append(got, site+": "+types.ExprString(cause))
			}
		}
	}
	require.ElementsMatch(t, []string{
		"bpsWSRead = " + ws,
		"upstreamStatusOf(err): " + read,
		"preDeliveryFailure.err: " + read,
		"code: withBPSReadVeto(callErr, " + ws + ")",
	}, got)
}

type bpsTestStatusError int

func (e bpsTestStatusError) Error() string   { return "BPS test upstream status" }
func (e bpsTestStatusError) StatusCode() int { return int(e) }

func TestBPSResponsesPreservesProviderNeutralStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{name: "rate", err: bpsTestStatusError(http.StatusTooManyRequests), code: http.StatusTooManyRequests},
		{name: "policy", err: bpsTestStatusError(http.StatusForbidden), code: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, safe := bpsErrorResponse(tc.err)
			require.Equal(t, tc.code, code)
			require.ErrorIs(t, safe, tc.err)
			require.Equal(t, "BPS upstream rejected request", safe.Error())
		})
	}
}

// bpsTestRawError 模拟 SDK 的 APIError：带状态码和原始错误体。
type bpsTestRawError struct{ body string }

func (e bpsTestRawError) Error() string   { return "bps: upstream error" }
func (e bpsTestRawError) StatusCode() int { return http.StatusBadRequest }
func (e bpsTestRawError) RawJSON() string { return e.body }

// TestBPSUpstreamBodyFlowsToPipeline 上游错误体必须像 codex/静态 key 一样进入
// pipeline：规则可按 error.message 匹配，err_logs 落真实原因，WS 面回上游 message。
func TestBPSUpstreamBodyFlowsToPipeline(t *testing.T) {
	raw := `{"error":{"message":"model is not available for this account","type":"invalid_request_error"}}`
	cause := bpsTestRawError{body: raw}

	code, safe := bpsErrorResponse(cause)
	require.Equal(t, http.StatusBadRequest, code)
	require.JSONEq(t, raw, string(upstreamBody(safe)), "bpsAttemptError 必须透出上游 body")
	require.Equal(t, "model is not available for this account", upstreamErrMsg(upstreamBody(safe)))

	p := &Proxy{}
	w := httptest.NewRecorder()
	code, body, handled, handledErr := p.bpsHTTPError(context.Background(), w, "req", 1, time.Now(),
		&api.Selection{AccountID: 1}, "gpt-5.1", cause, nil)
	require.False(t, handled)
	require.Equal(t, http.StatusBadRequest, code)
	require.JSONEq(t, raw, string(body), "HTTP 面把上游 body 交给 pipeline")
	require.ErrorIs(t, handledErr, cause)

	code, msg, _, handled, _ := p.bpsWSError("req", &api.Selection{AccountID: 1}, "gpt-5.1", cause)
	require.False(t, handled)
	require.Equal(t, http.StatusBadRequest, code)
	require.Equal(t, "model is not available for this account", string(msg), "WS 面优先用上游 error.message")
}

func TestBPSResponsesNeverFallsThroughStaticCaller(t *testing.T) {
	p := &Proxy{cfg: Config{UsageCapture: false}}
	sel := &api.Selection{
		AccountID:      7,
		CredentialType: credential.TypeBPS,
		Model:          "gpt-4o",
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	w := httptest.NewRecorder()
	code, _, handled, err := (&responsesCaller{p: p}).Call(
		context.Background(), w, req, "rid", 10, time.Now(), sel, "must-not-be-used", []byte(`{"model":"gpt-4o"}`), false,
	)
	require.NoError(t, err)
	require.True(t, handled)
	require.Zero(t, code)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), "BPS responses unavailable")
}

// TestBPSContinuationPolicy BPS 没有服务端续接：只跳过解析，不碰 body。
//
// 判据是 Selection 上的**构造期政策位**（预留装配点按两条逐 Type 能力位算好），
// 数据面只读这一位；位本身的取值由 scheduler 的 TestSkipContinuationFor* 守。
func TestBPSContinuationPolicy(t *testing.T) {
	require.True(t, bpsSkipsContinuation(&api.Selection{SkipContinuation: true}))
	require.False(t, bpsSkipsContinuation(&api.Selection{CredentialType: credential.TypeAPIKey}),
		"静态 key 通道要吃绑定账本 ⇒ 绝不跳过解析（即便凭据类型被夹具设成 api_key）")
	require.False(t, bpsSkipsContinuation(nil))

	// 两条车道必须都用共享入口，判定后直接跳过解析，不改 body。
	for _, name := range []string{"caller.go", "caller_responses_ws.go"} {
		src, err := os.ReadFile(name)
		require.NoError(t, err, name)
		require.Contains(t, string(src), "p.admitContinuation(&in, &d)", name)
		require.NotContains(t, string(src), "bpsStripContinuation", name)
	}
	src, err := os.ReadFile("admission_route.go")
	require.NoError(t, err)
	require.Contains(t, string(src), "bpsSkipsContinuation(d.sel)")
	require.NotContains(t, string(src), "bpsStripContinuation")
	in := firstRoute{ctx: t.Context(), r: contResponsesReq(admissionFollowUp), prevID: "resp_prev"}
	d := firstDispatch{sel: &api.Selection{SkipContinuation: true}}
	(&Proxy{}).admitContinuation(&in, &d)
	require.Nil(t, d.local, "must skip lookup even with no store")
	require.Nil(t, d.binding)
	d.sel.SkipContinuation = false
	(&Proxy{}).admitContinuation(&in, &d)
	require.Same(t, errContUnavailable, d.local, "otherwise the same plan must resolve the binding")
}

// TestBPSContinuationIDDuplicateAllowed 回退入口的 previous_response_id 重复拒绝：
// BPS 侧字段由 SDK 丢弃，c3api 不再为它做单遍扫描。
func TestBPSContinuationIDDuplicateAllowed(t *testing.T) {
	require.ElementsMatch(t, []string{"model", "stream"}, sensitiveBodyKeys)
	dup := []byte(`{"model":"m","previous_response_id":"a","previous_response_id":"b"}`)
	require.Empty(t, duplicateTopLevelKey(dup, sensitiveBodyKeys))
	escaped := []byte(`{"model":"m","previous_\u0072esponse_id":"a","previous_response_id":"b"}`)
	require.Empty(t, duplicateTopLevelKey(escaped, sensitiveBodyKeys))
}
