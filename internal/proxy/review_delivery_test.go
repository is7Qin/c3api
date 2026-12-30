// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/sserelay"
)

func waitReviewDeadline(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
		if ctx.Err() != context.DeadlineExceeded {
			t.Errorf("expected review deadline, got %v", ctx.Err())
		}
	case <-time.After(4 * time.Second):
		t.Error("review budget never expired")
	}
}

func reviewDeliveryFixture(t *testing.T, rt http.RoundTripper, tr domain.CodexResponsesTransport, successor bool, rules ...domain.Rule) (*retryFixture, *healthReadback) {
	t.Helper()
	mr := miniredis.RunT(t)
	_, other := preDeliveryCodexAccount(11)
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, tr, codexPATExt(10, "fixture"), []*domain.Account{other}, rules...)
	f.cfg.UpstreamTimeout, f.cfg.UpstreamStreamTimeout = time.Second, time.Second
	pinWSRoute(f.Proxy, 10)
	suspendForReview(t, mr, f)
	if successor {
		pinWSRoute(f.Proxy, 10, 11)
	}
	return f, hr
}

func reviewPrices(t *testing.T, f *retryFixture) *fakePriceLookup {
	t.Helper()
	f.cfg.BillingCapture = true
	prices := &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricing()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}}
	f.bill = &BillingHooks{Resolver: prices, Balances: reloadBalances(t, map[int64]int64{1: domain.MoneyUnitsPerUSD})}
	return prices
}

// Check the HTTP/1 footer, not just the last event. A valid delivery does not
// entitle slow cleanup to clear a review after its original deadline.
func TestReviewHTTPResponseLifetime(t *testing.T) {
	raw := sseData("", t6RespDone)
	for _, mode := range []string{"open", "open retry", "idle", "idle retry", "stream", "stream late close", "aggregate", "aggregate late settlement", "aggregate expired"} {
		t.Run(mode, func(t *testing.T) {
			var calls, closed atomic.Int32
			var upstream context.Context
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				upstream = r.Context()
				if calls.Add(1) == 1 {
					switch strings.Fields(mode)[0] {
					case "open":
						waitReviewDeadline(t, upstream)
						return nil, upstream.Err()
					case "idle":
						return idleHTTPResponse(t, r, false), nil
					}
				}
				body := quotaCloseBody{strings.NewReader(raw), func() {
					closed.Add(1)
					if mode == "stream late close" || mode == "aggregate expired" {
						waitReviewDeadline(t, upstream)
					}
				}}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			})
			retry := strings.HasSuffix(mode, "retry")
			f, hr := reviewDeliveryFixture(t, rt, "http", retry)
			q, tap := wireObserverHarness(t, f.Proxy)
			if mode == "aggregate late settlement" {
				f.pipelineFlowAppend = func(o AttemptOutcome) {
					tap.append(o)
					if o.Result == ResultSuccess {
						waitReviewDeadline(t, upstream) // after Write + Flush, before Finish
					}
				}
			}
			request, status, want := retryRequest, 200, raw
			if strings.HasPrefix(mode, "aggregate") {
				request = `{"model":"gpt-4o","input":"fixture"}`
				want = `{"id":"","object":"response","status":"completed","output":[],"usage":` + t6RespUsage + `}`
			}
			if mode == "idle" || mode == "open" || mode == "aggregate expired" {
				status = 502
			}
			body, readErr := pressureH1Request(t, f.Proxy, status, nil, contResponsesReq(request))
			require.NoError(t, readErr, body)
			stage, until, _ := reviewRecord(t, hr)
			require.Zero(t, until)
			if mode == "stream" || mode == "aggregate" {
				require.Zero(t, stage)
			} else {
				require.EqualValues(t, 1, stage)
			}
			require.Zero(t, q.GlobalInflight())
			if retry {
				require.EqualValues(t, 2, calls.Load())
				require.Equal(t, string(domain.ErrTimeout), f.attempts.snapshot()[0].ErrorType)
				require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
			} else {
				require.EqualValues(t, 1, calls.Load())
				if status == 502 {
					require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, body)
					if mode == "aggregate expired" {
						require.EqualValues(t, 1, closed.Load())
						require.Equal(t, domain.ErrTimeout, f.drain(t, 0, 502).ErrorType)
					} else {
						require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
					}
					return
				}
				requireExactlyOneSuccessObservation(t, q, tap, CallerCodexHTTP)
				require.EqualValues(t, 30, f.drain(t, 0, 200).TotalTokens)
			}
			require.EqualValues(t, 1, closed.Load())
			require.Equal(t, want, body)
		})
	}
}

type reviewArmWriter struct {
	http.ResponseWriter
	t                       *testing.T
	caller                  *reviewCaller
	afterHeartbeat          chan struct{} // hold the next arm instead of the first
	unsupported, failClear  bool
	guards, headers, writes int
}

func (w *reviewArmWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *reviewArmWriter) SetWriteDeadline(d time.Time) error {
	w.guards++
	if w.failClear && d.IsZero() {
		return io.ErrClosedPipe
	}
	if !w.unsupported {
		if err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(d); err != nil {
			w.t.Error(err)
			return err
		}
	}
	delay := w.guards == 1
	if w.afterHeartbeat != nil {
		delay = !d.IsZero() && w.writes == 1
		if delay {
			close(w.afterHeartbeat)
			w.afterHeartbeat = nil
		}
	}
	if delay {
		if w.caller.ctx == nil {
			w.t.Error("no physical arm before dispatch")
			return io.ErrClosedPipe
		}
		if deadline, ok := w.caller.ctx.Deadline(); !ok || !d.Equal(deadline) || w.caller.ctx.Err() != nil {
			w.t.Error("expected a live review deadline at arm")
		}
		if !w.failClear {
			waitReviewDeadline(w.t, w.caller.ctx)
		}
	}
	if w.unsupported {
		return http.ErrNotSupported
	}
	return nil
}

func (w *reviewArmWriter) WriteHeader(status int) {
	w.headers++
	w.ResponseWriter.WriteHeader(status)
}
func (w *reviewArmWriter) Write(body []byte) (int, error) {
	w.writes++
	return w.ResponseWriter.Write(body)
}

func (w *reviewArmWriter) serve(f *retryFixture, status int, payload string) (string, error) {
	w.caller = &reviewCaller{}
	w.caller.wrap(f, "")
	router := AIRouter(f.Proxy)
	done := make(chan struct{})
	handler := http.HandlerFunc(func(dst http.ResponseWriter, r *http.Request) {
		defer close(done)
		w.ResponseWriter = dst
		router.ServeHTTP(w, r)
	})
	body, err := servePressureH1(w.t, handler, status, nil, contResponsesReq(payload))
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		w.t.Fatal("handler did not exit")
	}
	return body, err
}

func TestReviewGuardClearFailure(t *testing.T) {
	for _, mode := range []string{"heartbeat", "stream", "aggregate"} {
		t.Run(mode, func(t *testing.T) {
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				if mode == "heartbeat" && posts == 1 {
					return reasoningReply(r, 200, preDeliveryPingFrame), nil
				}
				return reasoningReply(r, 200, sseData("", t6RespDone)), nil
			})
			f, hr := reviewDeliveryFixture(t, rt, "http", true)
			q, tap := wireObserverHarness(t, f.Proxy)
			reviewPrices(t, f)
			payload := retryRequest
			if mode == "aggregate" {
				payload = strings.Replace(payload, "true", "false", 1)
			}
			w := &reviewArmWriter{t: t, failClear: true}
			body, err := w.serve(f, 200, payload)
			require.NoError(t, err)
			require.Equal(t, 1, posts, "a failed clear cannot hand off a heartbeat")
			require.Equal(t, 2, w.guards, "one arm, one failed clear, no renewal")
			require.Equal(t, 1, w.writes)
			require.Zero(t, q.GlobalInflight())
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			if mode == "aggregate" {
				require.Contains(t, body, `"status":"completed"`)
				requireExactlyOneSuccessObservation(t, q, tap, CallerCodexHTTP)
				require.Positive(t, f.drain(t, 0, 200).Cost)
				return
			}
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Len(t, es, 1)
			require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			if mode == "heartbeat" {
				require.Equal(t, ": keepalive\n", body)
				require.Empty(t, us)
				requireCommitState(t, es[0], CommitNotSent)
			} else {
				require.Equal(t, sseData("", t6RespDone), body)
				require.Len(t, us, 1)
				require.EqualValues(t, 30, us[0].TotalTokens)
				requireCommitState(t, es[0], CommitSentAmbiguous)
			}
		})
	}
}

// A physically installed deadline can elapse before its setter returns. No
// header or write started, but neither the final sink nor a successor can use it.
func TestReviewHTTPResponseLifetimeArmExpiry(t *testing.T) {
	aggregate := strings.Replace(retryRequest, "true", "false", 1)
	for _, tc := range []struct {
		name, payload string
		heartbeat     bool
		status        int // 0: installed physical guard, no header possible
	}{
		{"aggregate", aggregate, false, 0}, {"stream", retryRequest, false, 0}, {"heartbeat", retryRequest, true, 0},
		{"aggregate unsupported", aggregate, false, 502}, {"stream unsupported", retryRequest, false, 502}, {"heartbeat unsupported", retryRequest, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				body := sseData("", t6RespDone)
				if posts == 1 && tc.heartbeat {
					body = preDeliveryPingFrame + body
				}
				return reasoningReply(r, 200, body), nil
			})
			f, hr := reviewDeliveryFixture(t, rt, "http", true)
			q, tap := wireObserverHarness(t, f.Proxy)
			prices := reviewPrices(t, f)
			w := &reviewArmWriter{t: t, unsupported: tc.status != 0}
			body, err := w.serve(f, tc.status, tc.payload)
			require.Equal(t, 1, w.guards, "no extension or reset")
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			require.Zero(t, q.GlobalInflight())
			if w.unsupported {
				require.NoError(t, err)
				if tc.heartbeat {
					require.Equal(t, 2, posts)
					require.Equal(t, sseData("", t6RespDone), body)
					require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
					return
				}
				require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, body)
			} else {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Empty(t, body)
				require.Equal(t, 1, posts, "an expired installed guard cannot be handed off")
				require.Zero(t, w.headers+w.writes, "do not attempt even a safe error under an expired guard")
			}
			require.Equal(t, 1, prices.call, "only precheck")
			require.Zero(t, snapshotQualityAttempts(q))
			require.Zero(t, f.sched.RuleEventsSubmitted())
			obs := tap.snapshot()
			require.Len(t, obs, 1)
			require.NoError(t, obs[0].Validate())
			require.True(t, obs[0].Terminal)
			require.False(t, obs[0].BusinessFrameSent)
			if tc.heartbeat {
				require.Zero(t, obs[0].Usage)
				require.Nil(t, obs[0].Timing.TTFTMS)
			} else {
				require.EqualValues(t, 20, obs[0].Usage.OutputTokens)
				require.EqualValues(t, 502, obs[0].HTTPStatus)
			}
			row := f.drain(t, 0, 502)
			require.NotNil(t, row.ErrorMessage)
			require.Equal(t, !tc.heartbeat, strings.Contains(*row.ErrorMessage, "已生成"))
		})
	}
}

// Only wrap the handle after the real scheduler and SDK have both acquired
// their review evidence. Observe StepIdentity on either side of admission.
type reviewCaller struct {
	UpstreamCaller
	ctx context.Context
	sel *api.Selection
}

func (c *reviewCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	return c.CallWithDelivery(ctx, w, r, id, group, start, sel, cred, body, stream, responseDelivery{})
}

func (c *reviewCaller) CallWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery responseDelivery) (int, []byte, bool, error) {
	copy := *sel
	c.ctx, c.sel = ctx, &copy
	return callUpstream(c.UpstreamCaller, ctx, w, r, id, group, start, &copy, cred, body, stream, delivery)
}

func (c *reviewCaller) wrap(f *retryFixture, dir domain.ProtocolConvert) {
	if dir == "" {
		c.UpstreamCaller, f.callers[domain.FormatOpenAIResponses] = f.callers[domain.FormatOpenAIResponses], c
	} else {
		c.UpstreamCaller, f.convCallers[dir] = f.convCallers[dir], c
	}
}

type reviewAdmissionWriter struct {
	*reviewWriteDeadline
	prepare, arm func()
	statuses     []int
}

func (w *reviewAdmissionWriter) Header() http.Header {
	if w.prepare != nil {
		w.prepare()
	}
	return w.ResponseRecorder.Header()
}

func (w *reviewAdmissionWriter) SetWriteDeadline(d time.Time) error {
	if !d.IsZero() && w.arm != nil {
		w.arm()
	}
	return w.reviewWriteDeadline.SetWriteDeadline(d)
}

func (w *reviewAdmissionWriter) WriteHeader(status int) {
	w.statuses = append(w.statuses, status)
	w.ResponseRecorder.WriteHeader(status)
}

func reviewKey(f *retryFixture, dir domain.ProtocolConvert) *keyQuota {
	m := activeKey(1, 1, 10)
	m.UserMaxConc, m.KeyMaxConc, m.HasQuota, m.Quota = 1, 1, true, domain.MoneyUnitsPerUSD
	if dir != "" {
		m.ProtocolConverts = []domain.ProtocolConvert{dir}
	}
	f.auth.Upsert("ck-1", m)
	return f.auth.gate.store.Load().quotas[1]
}

func requireReviewDenied(t *testing.T, w *reviewAdmissionWriter, o AttemptOutcome, row *domain.UsageLog, canceled, stream bool) {
	t.Helper()
	require.True(t, o.Terminal)
	require.False(t, o.BusinessFrameSent)
	require.False(t, o.IsCountedForQuality())
	require.Zero(t, row.Cost)
	require.EqualValues(t, 30, row.TotalTokens)
	require.EqualValues(t, 1, row.KeyID)
	require.EqualValues(t, 10, row.AccountID)
	requireCommitState(t, row, o.Commit)
	if canceled {
		require.Zero(t, w.current)
		require.Empty(t, w.statuses)
		require.Empty(t, w.Body.String())
		require.Equal(t, ResultClientCancel, o.Result)
		require.Zero(t, o.HTTPStatus)
		require.Equal(t, CommitNotSent, o.Commit)
		require.Equal(t, domain.ErrAbort, row.ErrorType)
		if stream {
			require.Equal(t, 200, row.StatusCode)
		} else {
			require.Equal(t, 499, row.StatusCode)
		}
	} else {
		require.Equal(t, []int{502}, w.statuses)
		require.Zero(t, w.onWrite)
		require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
		require.Equal(t, ResultFailed, o.Result)
		require.EqualValues(t, 502, o.HTTPStatus)
		require.Equal(t, CommitUpstreamResponded, o.Commit)
		require.Equal(t, domain.ErrTimeout, row.ErrorType)
		require.Equal(t, 502, row.StatusCode)
	}
}

func TestReviewFirstWriteExpired(t *testing.T) {
	for _, lane := range rejectionLanes(false)[:2] {
		for _, mode := range []string{"ok", "expired", "cancel", "arm cancel", "parent lag cancel", "write", "flush", "stream expired", "stream cancel", "stream parent lag cancel", "ws", "lazy 1009"} {
			t.Run(strings.TrimPrefix(lane.path, "/v1/")+"/"+mode, func(t *testing.T) {
				stream := strings.HasPrefix(mode, "stream")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				caller := &reviewCaller{}
				posts, closes := 0, 0
				h := &terminalHandle{closes: &closes}
				w := &reviewAdmissionWriter{reviewWriteDeadline: &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}}
				tr := domain.CodexResponsesTransportHTTP
				var ws *codexWSUpstream
				var upgrade http.RoundTripper
				if mode == "ws" || mode == "lazy 1009" {
					tr = domain.CodexResponsesTransportWS
					ws = &codexWSUpstream{last: 200, frameScript: []string{t6RespDone}}
					if mode == "lazy 1009" {
						ws.closeCode, ws.frameScript = websocket.StatusMessageTooBig, []string{}
					}
					up := newCodexWSServer(t, ws)
					upgrade = newFirstFrameGuardTransport(t, up.URL)
					if mode == "ws" {
						// Header preparation follows successful conversion but precedes admission.
						w.prepare = func() {
							if len(ws.framesSnapshot()) != 0 {
								w.prepare = nil
								h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
								waitReviewDeadline(t, caller.ctx)
							}
						}
					}
				}
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return upgrade.RoundTrip(r)
					}
					defer r.Body.Close()
					posts++
					stop := func() {
						switch mode {
						case "expired", "stream expired", "lazy 1009":
							waitReviewDeadline(t, caller.ctx)
						case "cancel", "stream cancel":
							cancel()
						case "parent lag cancel", "stream parent lag cancel":
							d, _ := ctx.Deadline()
							limit, ok := caller.ctx.Deadline()
							require.True(t, ok && limit.Equal(d))
							<-time.After(time.Until(d))
							require.NoError(t, ctx.Err(), "ingress Done must still be pending")
						}
					}
					raw := sseData("", t6RespDone)
					var src io.Reader = strings.NewReader(raw)
					if stream {
						// The next Read starts live and returns the last delimiter after Done.
						src = io.MultiReader(strings.NewReader(raw[:len(raw)-1]), terminalTail(func() error { stop(); return io.EOF }), strings.NewReader("\n"))
					}
					body := quotaCloseBody{src, func() {
						closes++
						if closes == 1 {
							h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
						}
						if !stream {
							stop()
						}
					}}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
				})
				f, hr := reviewDeliveryFixture(t, rt, tr, true)
				payload := strings.Replace(retryRequest, "true", "false", 1)
				caller.wrap(f, lane.dir)
				if lane.dir != "" {
					payload = lane.body
				}
				if stream {
					payload = strings.Replace(payload, "false", "true", 1)
				}
				quota := reviewKey(f, lane.dir)
				prices := reviewPrices(t, f)
				q, tap := wireObserverHarness(t, f.Proxy)
				before := quota.consumed.Load()
				var dst http.ResponseWriter = w
				switch mode {
				case "arm cancel":
					w.arm = cancel // no header has been committed yet
				case "write":
					dst = &failWriter{w.ResponseRecorder}
				case "flush":
					dst = &flushFailWriter{ResponseRecorder: w.ResponseRecorder, err: io.ErrClosedPipe}
				}
				if strings.HasSuffix(mode, "parent lag cancel") {
					ctx = reviewLagContext{ctx, time.Now().Add(500 * time.Millisecond)}
				}
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, lane.path, strings.NewReader(payload))
				r.Header.Set("Authorization", "Bearer ck-1")
				AIRouter(f.Proxy).ServeHTTP(dst, r)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				if ws != nil {
					require.Len(t, ws.prewarmsSnapshot(), 1)
					require.Len(t, ws.framesSnapshot(), 1)
				}
				require.NotNil(t, h.SelectionHandle, "identity spy must be installed before settlement")
				if mode == "ws" {
					require.Zero(t, posts)
					require.Nil(t, w.prepare)
				} else {
					require.Equal(t, 1, posts)
					require.Equal(t, 1, closes)
				}
				stage, until, _ := reviewRecord(t, hr)
				require.Zero(t, until)
				obs := tap.snapshot()
				require.Len(t, obs, 1)
				o := obs[0]
				require.NoError(t, o.Validate())
				require.EqualValues(t, 10, o.AccountID)
				require.EqualValues(t, 1, o.Ordinal)
				require.EqualValues(t, 20, o.Usage.OutputTokens)
				require.Equal(t, stream, o.Timing.TTFTMS != nil)
				require.Zero(t, q.GlobalInflight())
				if mode == "ok" || mode == "write" || mode == "flush" {
					require.Equal(t, 200, w.Code)
					require.Equal(t, mode == "ok", stage == 0)
					require.Equal(t, []int{1}, h.stepped)
					require.Equal(t, ResultSuccess, o.Result)
					require.EqualValues(t, 1, snapshotQualityAttempts(q))
					require.Len(t, us, 1)
					require.Empty(t, es)
					require.Positive(t, us[0].Cost)
					require.Equal(t, us[0].Cost, quota.consumed.Load()-before)
					require.Equal(t, 2, prices.call)
					return
				}
				require.EqualValues(t, 1, stage)
				require.Empty(t, h.stepped)
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Zero(t, snapshotQualityAttempts(q), "local refusal must not penalize the upstream")
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Equal(t, before, quota.consumed.Load())
				require.Equal(t, 1, prices.call, "only the precheck may resolve prices")
				requireReviewDenied(t, w, o, es[0], strings.HasSuffix(mode, "cancel"), stream)
			})
		}
	}
}

// Hold only the return of the real Messages renderer, after SDK aggregation.
type reviewRenderCaller struct {
	*codexConvertedOutput
	p     *Proxy
	after func(error)
}

func (c *reviewRenderCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, _ string, body []byte, _ bool) (int, []byte, bool, error) {
	c.codexConvertedOutput = newCodexConvertedOutput(w, domain.ProtocolConvertMessToResp, "")
	ctx = c.ws.Bind(ctx, sel.CodexResponsesTransport)
	cred := sel.HandleOrDetached().Credential()
	return c.p.nonstreamCodexResponsesCore(ctx, r, id, group, start, sel, "gpt-4o", &cred, body, c)
}

func (c *reviewRenderCaller) Render(raw []byte) ([]byte, error) {
	body, err := c.codexConvertedOutput.Render(raw)
	c.after(err)
	return body, err
}

func TestReviewRenderFailure(t *testing.T) {
	overflow := strings.Replace(t6RespDone, `"output_tokens":20`, `"output_tokens":20,"detail":1e1000`, 1)
	for _, mode := range []string{"live", "live ws", "expired", "expired ws", "expired 1009", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			tr := domain.CodexResponsesTransportHTTP
			var ws *codexWSUpstream
			var upgrade http.RoundTripper
			if strings.HasSuffix(mode, "ws") || mode == "expired 1009" {
				tr = domain.CodexResponsesTransportWS
				ws = &codexWSUpstream{last: 200, frameScript: []string{t6RespCreated, overflow}}
				if mode == "expired 1009" {
					ws.closeCode, ws.frameScript = websocket.StatusMessageTooBig, []string{}
				}
				upgrade = newFirstFrameGuardTransport(t, newCodexWSServer(t, ws).URL)
			}
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					return upgrade.RoundTrip(r)
				}
				defer r.Body.Close()
				posts++
				return reasoningReply(r, 200, sseData("", overflow)), nil
			})
			f, hr := reviewDeliveryFixture(t, rt, tr, true)
			prices := reviewPrices(t, f)
			q, flow := wireObserverHarness(t, f.Proxy)
			lane := rejectionLanes(false)[2]
			quota := reviewKey(f, lane.dir)
			before := quota.consumed.Load()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			renders := 0
			h := &terminalHandle{closes: &renders}
			caller := &reviewCaller{}
			caller.UpstreamCaller = &reviewRenderCaller{p: f.Proxy, after: func(err error) {
				require.ErrorContains(t, err, "protocol response conversion failed")
				renders++
				if renders == 1 {
					require.NoError(t, caller.ctx.Err())
					h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
					if strings.HasPrefix(mode, "expired") {
						waitReviewDeadline(t, caller.ctx)
					} else if mode == "cancel" {
						cancel()
					}
				}
			}}
			f.convCallers[lane.dir] = caller
			w := &reviewAdmissionWriter{reviewWriteDeadline: &reviewWriteDeadline{ResponseRecorder: httptest.NewRecorder()}}
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, lane.path, strings.NewReader(lane.body))
			r.Header.Set("Authorization", "Bearer ck-1")
			AIRouter(f.Proxy).ServeHTTP(w, r)
			want := 1
			if mode == "live" {
				want = 2
			}
			if ws != nil {
				require.Len(t, ws.framesSnapshot(), 1)
				require.Len(t, ws.prewarmsSnapshot(), 1)
			}
			if strings.HasSuffix(mode, "ws") {
				require.Zero(t, posts)
			} else {
				require.Equal(t, want, posts)
			}
			require.Equal(t, want, renders)
			require.NotNil(t, h.SelectionHandle)
			require.Empty(t, h.stepped)
			require.Zero(t, q.GlobalInflight())
			require.Equal(t, before, quota.consumed.Load())
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			if strings.HasPrefix(mode, "live") {
				require.Equal(t, 502, w.Code)
				row := f.drain(t, want, 500)
				require.Contains(t, *row.ErrorMessage, "protocol response conversion failed")
				return
			}
			require.Zero(t, snapshotQualityAttempts(q))
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Equal(t, 1, prices.call)
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			o := obs[0]
			require.NoError(t, o.Validate())
			require.Nil(t, o.Timing.TTFTMS)
			require.EqualValues(t, 20, o.Usage.OutputTokens)
			status := 502
			if mode == "cancel" {
				status = 499
			}
			requireReviewDenied(t, w, o, f.drain(t, 0, status), mode == "cancel", false)
		})
	}
}

// The transport can itself return context.DeadlineExceeded while the attempt
// is still live. Crossing the logical deadline later in Close must not turn
// that direct read error into a local admission denial.
func TestReviewFirstWriteExpiredAfterReadError(t *testing.T) {
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		raw := sseData("message", t6RespDone)
		src := io.MultiReader(strings.NewReader(raw), terminalTail(func() error {
			require.NoError(t, r.Context().Err())
			return context.DeadlineExceeded
		}))
		body := quotaCloseBody{src, func() { waitReviewDeadline(t, r.Context()) }}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
	})
	f, _ := reviewDeliveryFixture(t, rt, "http", false)
	q, _ := wireObserverHarness(t, f.Proxy)
	w := rejectionLanes(true)[1].serve(f)
	require.Equal(t, 502, w.Code)
	requireCommitState(t, f.drain(t, 1, 0), CommitNotSent)
	require.EqualValues(t, 1, snapshotQualityAttempts(q), "a real upstream error remains a quality sample")
}

// The real HTTP transport can return context.Cause instead of ctx.Err from a
// pending Read. A dropped mapping and that teardown must not cause a second POST.
func TestReviewFirstWriteExpiredPendingRead(t *testing.T) {
	for _, provider := range []string{"static", "codex"} {
		t.Run(provider, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if posts.Add(1) > 1 {
					_, _ = io.WriteString(w, sseData("", t6RespDone))
					return
				}
				_, _ = io.WriteString(w, sseData("message", t6RespDone))
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					t.Error("upstream did not receive request cancellation")
				}
			}))
			defer server.Close()
			rt := server.Client().Transport
			if provider == "codex" {
				rt = newFirstFrameGuardTransport(t, server.URL)
			}
			f := newRetryFixture(t, rt, "http", 2, true)
			if provider == "static" {
				f.staticOnly(t, rt, server.URL)
			}
			f.cfg.UpstreamStreamTimeout = time.Second
			prices := reviewPrices(t, f)
			q, tap := wireObserverHarness(t, f.Proxy)
			w := rejectionLanes(true)[1].serve(f)
			require.EqualValues(t, 1, posts.Load())
			require.Equal(t, 502, w.Code)
			require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
			obs := tap.snapshot()
			require.Len(t, obs, 1)
			require.NoError(t, obs[0].Validate())
			require.True(t, obs[0].Terminal)
			require.False(t, obs[0].BusinessFrameSent)
			require.EqualValues(t, 20, obs[0].Usage.OutputTokens)
			require.EqualValues(t, 502, obs[0].HTTPStatus)
			require.Zero(t, q.GlobalInflight())
			require.Zero(t, snapshotQualityAttempts(q))
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Equal(t, 1, prices.call)
			row := f.drain(t, 0, 502)
			requireCommitState(t, row, CommitUpstreamResponded)
			require.EqualValues(t, 30, row.TotalTokens)
		})
	}
}

// SetWriteDeadline can also run on the watcher. The remaining calls are
// serialized by Output and inspected only after the caller has released it.
type reviewReceiptWriter struct {
	*httptest.ResponseRecorder
	arms, clears             atomic.Int32
	skipArms                 int32
	headers, writes, flushes int
	arm                      func(time.Time)
	armErr                   error
	flush                    func() error
}

func (w *reviewReceiptWriter) SetWriteDeadline(d time.Time) error {
	if d.IsZero() {
		w.clears.Add(1)
	} else if w.arms.Add(1) == w.skipArms+1 && w.arm != nil {
		w.arm(d)
	}
	return w.armErr
}

func (w *reviewReceiptWriter) WriteHeader(status int) {
	w.headers++
	w.ResponseRecorder.WriteHeader(status)
}

func (w *reviewReceiptWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.ResponseRecorder.Write(p)
}

func (w *reviewReceiptWriter) FlushError() error {
	w.flushes++
	w.Flush()
	if w.flush != nil {
		return w.flush()
	}
	return nil
}

func TestReviewGuardRejection(t *testing.T) {
	for _, mode := range []string{"live", "expired", "expired then disconnect", "expired quota", "lag quota"} {
		t.Run(mode, func(t *testing.T) {
			client, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
			ready := make(chan struct{})
			var budget context.Context
			frame := rejectionErr
			if strings.HasSuffix(mode, "quota") {
				frame = codexWSQuotaNoStatusFrame
			}
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				if posts > 1 {
					return reasoningReply(r, 200, sseData("", t6RespDone)), nil
				}
				// Return the rejection delimiter while the heartbeat is arming,
				// or just after a successful heartbeat in the live control.
				if mode == "live" {
					w.flush = func() error {
						if w.flushes == 1 {
							close(ready)
						}
						return nil
					}
				} else {
					if budget == nil {
						budget = r.Context()
					}
					w.arm = func(time.Time) { close(ready); waitReviewDeadline(t, budget) }
				}
				src := io.MultiReader(strings.NewReader(preDeliveryPreludeFrames+"data: "+frame+"\n"), terminalTail(func() error {
					select {
					case <-ready:
						require.NoError(t, r.Context().Err())
					case <-time.After(4 * time.Second):
						t.Fatal("heartbeat did not reach the wire guard")
					}
					return io.EOF
				}), strings.NewReader("\n"))
				body := io.NopCloser(src)
				if mode == "expired then disconnect" {
					body = quotaCloseBody{src, disconnect}
				}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			})
			sink, previous := new(recordingHealthSink), testRuleSink
			testRuleSink = sink
			t.Cleanup(func() { testRuleSink = previous })
			f, _ := reviewDeliveryFixture(t, rt, "http", true, domain.Rule{Name: "observe", Enabled: true, Priority: 1,
				Then: domain.RuleThen{Throttle: &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(1000))}}})
			f.cfg.StreamKeepaliveInterval = 50 * time.Millisecond
			if mode == "lag quota" {
				f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
					budget = parent
					return lagReviewDone(parent)
				}
			}
			q, tap := wireObserverHarness(t, f.Proxy)
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(client))
			require.Equal(t, 1, posts)
			require.Zero(t, q.GlobalInflight())
			obs := tap.snapshot()
			require.Len(t, obs, 1)
			require.NoError(t, obs[0].Validate())
			require.NotContains(t, w.Body.String(), "private-marker")
			if mode == "live" {
				require.Positive(t, w.writes)
				require.Equal(t, w.arms.Load(), w.clears.Load())
			} else {
				require.EqualValues(t, 1, w.arms.Load())
				require.Zero(t, w.clears.Load())
				require.Zero(t, w.headers+w.writes+w.flushes)
			}
			if strings.HasSuffix(mode, "quota") {
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Equal(t, domain.Err429, f.drain(t, 0, 429).ErrorType)
				return
			}
			require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
			f.sched.FlushRules()
			events := sink.eventsFor(10)
			require.Len(t, events, 1)
			require.Equal(t, rule.Kind4xx, events[0].kind)
			require.Equal(t, new(400), events[0].status)
			require.Equal(t, domain.Err4xx, f.drain(t, 0, 400).ErrorType)
		})
	}
}

type reviewDrainClear struct{ *reviewReceiptWriter }

func (w reviewDrainClear) SetWriteDeadline(d time.Time) error {
	err := w.reviewReceiptWriter.SetWriteDeadline(d)
	if d.IsZero() && w.clears.Load() == 2 {
		return io.ErrClosedPipe
	}
	return err
}

// A decided write only needs the ingress deadline, not the canceled child's
// cause. Release the same post-flush disconnect on either attribution path.
type reviewDeadlineGate struct {
	context.Context
	before func()
}

func (g reviewDeadlineGate) Deadline() (time.Time, bool) {
	g.before()
	return g.Context.Deadline()
}

// A buffered delta drains on the observed rejection. WriteThrough instead
// drains the terminal before the rejection in the same read can be consumed.
func TestReviewGuardRejectionDrain(t *testing.T) {
	delta := sseData("", t6RespDelta)
	for _, name := range []string{"live", "expired", "lag", "unsupported", "lag unsupported", "client", "short",
		"gateway first", "gateway first unsupported", "terminal gateway first", "terminal gateway first unsupported",
		"lag close", "lag close unsupported", "terminal lag close", "terminal lag close unsupported",
		"lag before arm", "terminal lag before arm", "lag flush", "terminal lag flush", "gateway crossover", "client crossover",
		"lag flush crossover", "terminal lag flush crossover", "lag flush tie", "terminal lag flush tie",
		"lag later ingress", "terminal lag later ingress", "lag earlier ingress", "terminal lag earlier ingress",
		"ingress lag", "ingress lag unsupported", "terminal ingress lag", "terminal ingress lag unsupported",
		"terminal live", "terminal expired", "terminal lag", "terminal unsupported", "terminal lag unsupported", "terminal client", "terminal short", "terminal clear"} {
		t.Run(name, func(t *testing.T) {
			mode, terminal := strings.CutPrefix(name, "terminal ")
			lateFlush := strings.HasPrefix(mode, "lag flush")
			second := delta
			if terminal {
				second = sseData("", t6RespDone)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var lag context.Context
			var cancelLag context.CancelFunc
			var budgetGate finalReadGate
			w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder(), skipArms: 1}
			if strings.HasSuffix(mode, "unsupported") {
				w.armErr = http.ErrNotSupported
				mode = strings.TrimSuffix(mode, " unsupported")
			}
			posts, closes := 0, 0
			caller := &reviewCaller{}
			h := &terminalHandle{closes: &closes}
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				resp := reasoningReply(r, 200, delta+second+sseData("", rejectionErr))
				resp.Body = quotaCloseBody{resp.Body, func() {
					closes++
					if mode == "gateway crossover" || mode == "client crossover" {
						require.True(t, budgetGate.fired.Load(), "the stop must cross the admission sample before Close")
						if mode == "client crossover" {
							require.ErrorIs(t, context.Cause(&budgetGate), context.Canceled)
							require.ErrorIs(t, ctx.Err(), context.Canceled)
						} else {
							require.ErrorIs(t, context.Cause(&budgetGate), errGatewayUpstreamTimeout)
							require.NoError(t, ctx.Err())
						}
					}
					if lateFlush {
						state := dispatchFromContext(caller.ctx).write.out.State()
						require.True(t, state.WriteDeadlineWon && state.SelfCanceled)
						if mode == "lag flush crossover" {
							require.ErrorIs(t, ctx.Err(), context.Canceled, "late disconnect must precede Close")
							t.Logf("physical deadline won before disconnect; child Err gate fired=%t", budgetGate.fired.Load())
						} else {
							require.NoError(t, ctx.Err())
							cancel()
						}
					}
					if mode == "lag close" {
						// Admission already failed at D. Propagate only the later
						// disconnect to the child whose timer is still pending.
						require.EqualValues(t, 2, w.arms.Load())
						require.Equal(t, 1, w.writes)
						require.Equal(t, 1, w.flushes)
						require.NoError(t, ctx.Err())
						require.NoError(t, lag.Err())
						cancel()
						cancelLag()
						require.ErrorIs(t, context.Cause(ctx), context.Canceled)
						require.ErrorIs(t, context.Cause(lag), context.Canceled)
					}
					h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
				}}
				return resp, nil
			})
			sink, observe := receiptRule(t)
			f, hr := reviewDeliveryFixture(t, rt, "http", true, observe)
			q, flow := wireObserverHarness(t, f.Proxy)
			reviewPrices(t, f)
			key := reviewKey(f, "")
			resetUpstreamRejectGate()
			t.Cleanup(resetUpstreamRejectGate)
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			if strings.HasPrefix(mode, "lag") {
				f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
					lag, cancelLag = lagReviewDone(parent)
					if mode == "lag flush crossover" {
						budgetGate.Context = lag
						return &budgetGate, cancelLag
					}
					return lag, cancelLag
				}
			}
			if lateFlush {
				ingress := &finalReadGate{Context: ctx, act: func() { budgetGate.armed.Store(true) }}
				switch mode {
				case "lag flush crossover":
					budgetGate.act = func() {
						if !ingress.armed.CompareAndSwap(true, false) {
							return
						}
						d, ok := lag.Deadline()
						require.True(t, ok && !time.Now().Before(d))
						require.ErrorIs(t, lag.Err(), context.Canceled)
						require.NoError(t, ingress.Context.Err())
						cancel()
					}
					ctx = reviewDeadlineGate{ingress, budgetGate.act}
				case "lag flush tie":
					ctx = reviewLagContext{ctx, time.Now().Add(500 * time.Millisecond)}
				}
				w.flush = func() error {
					if w.flushes == 2 {
						if mode == "lag flush tie" {
							d, _ := ctx.Deadline()
							limit, ok := lag.Deadline()
							require.True(t, ok && d.Equal(limit))
							<-time.After(time.Until(d))
						} else {
							waitReviewDeadline(t, caller.ctx)
						}
						require.NoError(t, lag.Err())
						ingress.armed.Store(true)
					}
					return nil
				}
			}
			if mode == "lag before arm" {
				// The second mapped frame is still in this Read. A delta can be
				// buffered; a terminal must pass through its own admission first.
				plan := codexDirectStreamPlan()
				mapped := 0
				plan.mapper = func(ev sserelay.Event) ([]byte, bool) {
					mapped++
					if mapped == 2 {
						waitReviewDeadline(t, caller.ctx)
						require.NoError(t, lag.Err())
					}
					return ev.Raw, false
				}
				f.callers[domain.FormatOpenAIResponses] = &reviewMappedCaller{p: f.Proxy, plan: plan}
			}
			caller.wrap(f, "")
			switch mode {
			case "gateway crossover", "client crossover":
				// After the rejection drain, stop the budget during the next Err
				// following a live ingress sample. Neither gate supplies a cause
				// or an error; both read the actual contexts.
				ingress := &finalReadGate{Context: ctx, act: func() { budgetGate.armed.Store(true) }}
				ctx = ingress
				f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
					child, stop := context.WithCancel(parent)
					budgetGate.Context = child
					budgetGate.act = func() {
						if mode == "gateway crossover" {
							waitReviewDeadline(t, child)
							return
						}
						// The disconnect propagates before D; attribution resumes after D.
						d, ok := child.Deadline()
						require.True(t, ok && time.Now().Before(d))
						cancel()
						require.ErrorIs(t, child.Err(), context.Canceled)
						require.True(t, time.Now().Before(d))
						<-time.After(time.Until(d))
					}
					return &budgetGate, stop
				}
				w.flush = func() error {
					if w.flushes == 2 {
						ingress.armed.Store(true)
					}
					return nil
				}
			case "lag later ingress", "lag earlier ingress":
				limit := 2 * time.Second
				if mode == "lag earlier ingress" {
					limit = 500 * time.Millisecond
				}
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, limit)
				defer stop()
			case "ingress lag":
				ctx = reviewLagContext{ctx, time.Now().Add(500 * time.Millisecond)}
			}
			w.arm = func(d time.Time) {
				require.NotNil(t, caller.ctx, "no physical arm before dispatch")
				switch mode {
				case "lag later ingress", "lag earlier ingress":
					limit, ok := ctx.Deadline()
					require.True(t, ok)
					if mode == "lag later ingress" {
						require.True(t, d.Before(limit))
					} else {
						require.True(t, d.Equal(limit)) // review capped by ingress
					}
					waitReviewDeadline(t, ctx)
					require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					require.NoError(t, lag.Err())
				case "ingress lag":
					limit, _ := ctx.Deadline()
					require.True(t, d.Equal(limit))
					<-time.After(time.Until(d))
					require.NoError(t, caller.ctx.Err(), "ingress notification still pending")
				case "gateway first":
					// The gateway already stopped admission before the client left.
					waitReviewDeadline(t, caller.ctx)
					require.ErrorIs(t, context.Cause(caller.ctx), errGatewayUpstreamTimeout)
					require.NoError(t, ctx.Err())
					cancel()
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				case "expired", "lag", "unsupported", "lag close":
					waitReviewDeadline(t, caller.ctx)
					if lag != nil {
						limit, _ := lag.Deadline()
						require.True(t, d.Equal(limit))
						require.False(t, time.Now().Before(d))
						require.NoError(t, lag.Err())
					}
				case "client":
					require.True(t, time.Now().Before(d))
					cancel()
					require.ErrorIs(t, caller.ctx.Err(), context.Canceled)
				}
			}
			var dst http.ResponseWriter = w
			switch mode {
			case "short":
				dst = &terminalWriter{ResponseRecorder: w.ResponseRecorder, fail: "short"}
			case "clear":
				dst = reviewDrainClear{w}
			}
			AIRouter(f.Proxy).ServeHTTP(dst, contResponsesReq(retryRequest).WithContext(ctx))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Equal(t, 1, posts)
			require.Equal(t, 1, closes)
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, q.GlobalInflight())
			require.Len(t, us, 1)
			require.NotContains(t, w.Body.String(), "private-marker")
			if terminal {
				require.EqualValues(t, 30, us[0].TotalTokens)
				require.Positive(t, us[0].Cost)
				require.Equal(t, us[0].Cost, key.consumed.Load())
			}
			stage, until, _ := reviewRecord(t, hr)
			require.Zero(t, until)
			f.sched.FlushRules()
			events := sink.eventsFor(10)
			if terminal && mode == "live" {
				require.Equal(t, delta+second, w.Body.String())
				require.Empty(t, es)
				require.Empty(t, warn.rejects(t))
				require.Zero(t, stage)
				require.Equal(t, []int{1}, h.stepped)
				requireExactlyOneSuccessObservation(t, q, flow, CallerCodexHTTP)
				return
			}
			require.Empty(t, h.stepped)
			require.Len(t, es, 1)
			require.Equal(t, us[0].RequestID, es[0].RequestID)
			require.EqualValues(t, 1, stage)
			rejects := warn.rejects(t)
			t.Logf("status=%d error=%s rules=%d diagnostics=%d", es[0].StatusCode, es[0].ErrorType, len(events), len(rejects))
			drained := lateFlush || mode == "gateway crossover" || mode == "client crossover"
			if drained {
				require.Equal(t, delta+second, w.Body.String())
				require.Equal(t, 2, w.writes)
				require.Equal(t, 2, w.flushes)
			}
			if mode == "short" || mode == "client" || mode == "client crossover" || mode == "ingress lag" || mode == "lag earlier ingress" || mode == "lag flush tie" || mode == "clear" {
				require.Empty(t, rejects)
				require.Equal(t, 200, es[0].StatusCode)
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Empty(t, events)
				switch mode {
				case "short":
					require.Equal(t, delta+second[:len(second)-1], w.Body.String())
				case "clear":
					require.Equal(t, delta+second, w.Body.String())
					require.EqualValues(t, 2, w.clears.Load())
				default:
					if !drained {
						require.Equal(t, delta, w.Body.String())
						require.Equal(t, 1, w.writes)
					}
					if mode == "lag flush tie" {
						requireCommitState(t, es[0], CommitSentAmbiguous) // lost an admitted physical write
					} else {
						requireCommitState(t, es[0], CommitResponseStarted)
					}
					obs := flow.snapshot()
					require.Len(t, obs, 1)
					require.Equal(t, ResultClientCancel, obs[0].Result)
				}
				return
			}
			if mode == "live" {
				require.True(t, strings.HasPrefix(w.Body.String(), delta+delta))
				require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
			} else if !drained {
				if mode == "lag before arm" {
					require.EqualValues(t, 1, w.arms.Load())
				} else {
					require.EqualValues(t, 2, w.arms.Load())
				}
				if w.armErr != nil {
					require.Zero(t, w.clears.Load())
				} else {
					require.EqualValues(t, 1, w.clears.Load())
				}
				require.Zero(t, w.headers)
				require.Equal(t, 1, w.writes)
				require.Equal(t, delta, w.Body.String())
			}
			if terminal {
				require.Equal(t, 0, es[0].StatusCode)
				require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
				require.Empty(t, events)
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Empty(t, rejects)
				requireCommitState(t, es[0], CommitSentAmbiguous)
				obs := flow.snapshot()
				require.Len(t, obs, 1)
				require.NoError(t, obs[0].Validate())
				require.Equal(t, ResultFailed, obs[0].Result)
				return
			}
			require.Equal(t, 400, es[0].StatusCode)
			require.Equal(t, domain.Err4xx, es[0].ErrorType)
			require.Len(t, events, 1)
			require.Equal(t, rule.Kind4xx, events[0].kind)
			require.Equal(t, new(400), events[0].status)
			require.Len(t, rejects, 1)
			require.Equal(t, rejectionCode, rejects[0]["up_code"])
			require.Equal(t, "upstream rejected request", rejects[0]["up_message"])
			require.NotContains(t, *es[0].ErrorMessage, "private-marker")
			requireCommitState(t, es[0], CommitSentAmbiguous)
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			require.NoError(t, obs[0].Validate())
			require.Equal(t, ResultFailed, obs[0].Result)
		})
	}
}

type reviewRevokedWriter struct{ *reviewReceiptWriter }

func (w reviewRevokedWriter) SetWriteDeadline(d time.Time) error {
	if !d.IsZero() && !d.After(time.Now()) {
		return http.ErrNotSupported // the watcher cannot supply the wire veto
	}
	return w.reviewReceiptWriter.SetWriteDeadline(d)
}

// An in-flight heartbeat returns nil after cancellation. Its retained physical
// guard, not a wire error or a successful interruption, prevents lending.
func TestReviewGuardUnreturned(t *testing.T) {
	for _, mode := range []string{"retained", "unsupported", "returned"} {
		t.Run(mode, func(t *testing.T) {
			w := reviewRevokedWriter{&reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}}
			if mode == "unsupported" {
				w.armErr = http.ErrNotSupported
			}
			var budget atomic.Pointer[h7BudgetCtx]
			ready := make(chan struct{})
			w.flush = func() error {
				if w.flushes == 1 {
					if mode != "returned" {
						budget.Load().trigger()
					}
					close(ready)
				}
				return nil
			}
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				if posts > 1 {
					return reasoningReply(r, 200, sseData("", t6RespDone)), nil
				}
				// The pending Read returns only the final delimiter after Flush.
				src := io.MultiReader(strings.NewReader(preDeliveryPreludeFrames+"data: "+progressPE+"\n"), terminalTail(func() error {
					waitAdmissionWSDone(t, ready)
					return io.EOF
				}), strings.NewReader("\n"))
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(src)}, nil
			})
			f, hr := reviewDeliveryFixture(t, rt, "http", true)
			f.streamBudget = replayBudget(&budget)
			f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
			q, flow := wireObserverHarness(t, f.Proxy)
			probe := &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: 10}
			f.chatAttempt = probe
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			require.Equal(t, routeHeartbeat, probe.handoff.stream.route)
			require.True(t, probe.handoff.recognized)
			require.False(t, probe.handoff.writeExpired)
			require.Equal(t, mode == "retained", probe.handoff.guardUnreturned)
			require.EqualValues(t, 1, w.arms.Load())
			require.Equal(t, mode == "returned", w.clears.Load() == 1)
			require.Zero(t, q.GlobalInflight())
			obs := flow.snapshot()
			require.Len(t, obs, posts)
			require.NoError(t, obs[0].Validate())
			require.EqualValues(t, 10, obs[0].AccountID)
			require.Equal(t, ResultFailed, obs[0].Result)
			require.Zero(t, obs[0].Usage)
			require.False(t, obs[0].BusinessFrameSent)
			require.EqualValues(t, posts, snapshotQualityAttempts(q))
			require.Len(t, collectFlowRows(q), posts)
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			if mode == "retained" {
				require.Equal(t, 1, posts)
				require.Equal(t, ": keepalive\n", w.Body.String())
				require.Equal(t, 1, w.writes)
				row := f.drain(t, 1, 0)
				f.requireOneReservation(t, 10)
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				require.Equal(t, domain.ErrNetwork, row.ErrorType)
				require.Zero(t, row.TotalTokens)
				requireCommitState(t, row, CommitUpstreamResponded)
				requireStreamObservation(t, row, 64, 0, new(false))
				return
			}
			require.Equal(t, 2, posts)
			require.Equal(t, ": keepalive\n"+sseData("", t6RespDone), w.Body.String())
			require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
		})
	}
}

func TestReviewGuardManagedRejection(t *testing.T) {
	// The managed read returns the SDK's refusal directly, not a masked error.
	// Release the refusal only after the heartbeat setter holds the write lock.
	ready := make(chan struct{})
	ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		select {
		case <-ready:
		case <-time.After(4 * time.Second):
			t.Error("missing review guard")
			return
		}
		if err := c.Write(t.Context(), websocket.MessageText, []byte(wsRoundLimit)); err != nil {
			t.Error(err)
		}
		_, _, _ = c.Read(t.Context())
	}}
	up := newCodexWSServer(t, ws)
	f, _ := reviewDeliveryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", true)
	f.cfg.StreamKeepaliveInterval = 50 * time.Millisecond
	w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
	f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
		w.arm = func(time.Time) { close(ready); waitReviewDeadline(t, parent) }
		return lagReviewDone(parent)
	}
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
	require.Len(t, ws.framesSnapshot(), 1)
	require.EqualValues(t, 1, w.arms.Load())
	require.Zero(t, w.clears.Load())
	require.Zero(t, w.headers+w.writes+w.flushes)
	require.Equal(t, domain.Err429, f.drain(t, 0, 429).ErrorType)
	require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
}

// Withhold the budget's timer signal while retaining the real review deadline.
type reviewLagContext struct {
	context.Context
	d time.Time
}

func (c reviewLagContext) Deadline() (time.Time, bool) { return c.d, true }

func lagReviewDone(parent context.Context) (context.Context, context.CancelFunc) {
	d, _ := parent.Deadline()
	child, cancel := context.WithCancel(context.WithoutCancel(parent))
	return reviewLagContext{child, d}, cancel
}

// A heartbeat changes the error wire, not the veto for a refused prelude.
// Exercise both hold limits with a real review deadline but a pending Done.
func TestReviewGuardPreludeHandoff(t *testing.T) {
	for _, mode := range []string{"http", "ws", "held", "uncommitted", "installed"} {
		t.Run(mode, func(t *testing.T) {
			w := &reviewArmWriter{t: t, unsupported: mode != "installed"}
			status, prefix := 200, preDeliveryPingFrame
			if mode == "uncommitted" {
				status, prefix = 502, ""
			} else {
				w.afterHeartbeat = make(chan struct{})
			}
			tr := domain.CodexResponsesTransportHTTP
			var upgrade http.RoundTripper
			var ws *codexWSUpstream
			if mode == "ws" {
				// Release a >256 KiB lifecycle frame while the second timer heartbeat
				// holds the writer. The first heartbeat has already been flushed.
				tr = domain.CodexResponsesTransportWS
				frame := `{"type":"response.created","response":{"id":"resp_pre","text":"` + strings.Repeat("a", 256<<10) + `"}}`
				upgrade, ws = finalRefusalAfter(t, frame, w.afterHeartbeat)
			}
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && upgrade != nil {
					return upgrade.RoundTrip(r)
				}
				defer r.Body.Close()
				posts++
				if posts > 1 || ws != nil {
					return reasoningReply(r, 200, sseData("", t6RespDone)), nil
				}
				metadata := sseData("", `{"type":"response.metadata"}`)
				if mode == "held" {
					// Same deadline error, but 64 frames are dropped without WriteFrame.
					src := io.MultiReader(strings.NewReader(prefix+strings.Repeat(metadata, 64)), terminalTail(func() error {
						waitReviewDeadline(t, w.caller.ctx)
						return context.DeadlineExceeded
					}))
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(src)}, nil
				}
				return reasoningReply(r, 200, prefix+strings.Repeat(metadata, 65)), nil
			})
			f, hr := reviewDeliveryFixture(t, rt, tr, true)
			f.cfg.StreamKeepaliveInterval = 0
			if ws != nil {
				f.cfg.StreamKeepaliveInterval = 50 * time.Millisecond
			}
			probe := &handoffAttempt{upstreamAttempt: f.chatAttempt, firstID: 10}
			f.chatAttempt = probe
			f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
				if dispatchFromContext(parent).attempt.AccountID == probe.firstID {
					return lagReviewDone(parent)
				}
				return context.WithCancel(parent)
			}
			q, flow := wireObserverHarness(t, f.Proxy)
			body, err := w.serve(f, status, retryRequest)
			creates := 0
			if ws != nil {
				require.Equal(t, 1, ws.upgradesN())
				creates = len(ws.framesSnapshot()) // excludes prewarm
				require.Equal(t, 1, creates)
			}
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			require.Zero(t, q.GlobalInflight())
			require.NotContains(t, body, "response.metadata")
			require.NotContains(t, body, "response.created")
			if mode == "held" {
				require.NoError(t, err)
				require.Equal(t, routeHeartbeat, probe.handoff.stream.route)
				require.False(t, probe.handoff.stream.evidence.veto)
				require.Equal(t, 2, posts)
				require.Equal(t, ": keepalive\n"+sseData("", t6RespDone), body)
				require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
				return
			}
			require.Equal(t, 1, posts+creates, "posts=%d creates=%d handoff=%+v advice=%+v", posts, creates, probe.handoff, probe.handoff.stream.evidence)
			f.requireOneReservation(t, 10)
			obs, edges := flow.snapshot(), collectFlowRows(q)
			require.Len(t, obs, 1)
			require.Equal(t, ResultFailed, obs[0].Result)
			require.False(t, obs[0].BusinessFrameSent)
			require.Zero(t, obs[0].Usage)
			require.Len(t, edges, 1)
			require.EqualValues(t, 1, edges[0].Ordinal)
			require.True(t, edges[0].IsTerminal)
			if mode == "installed" {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Equal(t, 3, w.guards) // heartbeat arm/clear, expired frame guard
				require.Equal(t, 1, w.writes)
				require.Equal(t, ": keepalive\n", body)
				require.Equal(t, routeLocal, probe.handoff.stream.route)
				require.Equal(t, domain.ErrTimeout, f.drain(t, 0, 502).ErrorType)
				return
			}
			require.NoError(t, err)
			heartbeat := mode != "uncommitted"
			route := routeUncommitted
			if heartbeat {
				route = routeHeartbeat
			}
			require.Equal(t, route, probe.handoff.stream.route)
			require.Equal(t, recoveryEvidence{veto: true}, probe.handoff.stream.evidence)
			row := f.drain(t, 1, 0)
			require.Zero(t, row.TotalTokens)
			require.Equal(t, new(int16(1)), row.AttemptOrdinal)
			attempts := f.attempts.snapshot()
			requireAttemptRow(t, attempts, domain.ErrTimeout, 10)
			require.EqualValues(t, 1, attempts[0].Ordinal)
			require.Equal(t, row.RequestID, attempts[0].RequestID)
			if heartbeat {
				requireCommitState(t, row, CommitUpstreamResponded)
				require.True(t, strings.HasPrefix(body, ": keepalive\nevent: error\n"))
				require.Equal(t, []string{"", "response.failed"}, sseTopLevelTypes(body))
			} else {
				requireCommitState(t, row, CommitNotSent)
				require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, body)
			}
		})
	}
}

// Publication binds this dispatch without charging it. Denial of the next
// generated frame is local; a real upstream refusal still takes routeBound.
func TestReviewPublishedDenial(t *testing.T) {
	for _, prefix := range []string{"matched", "overflow"} {
		for _, mode := range []string{"completed", "incomplete", "ingress", "ordinary", "ordinary late"} {
			t.Run(prefix+"/"+mode, func(t *testing.T) {
				frames := []string{t6RespCreated, progressFrame}
				if prefix == "overflow" {
					frames = []string{paddedProgress(protocolMetadataFrame, 256<<10)}
				}
				visible := progressWire(frames...)
				ordinary := strings.HasPrefix(mode, "ordinary")
				last := t6RespDone
				if ordinary {
					last = wsRoundLimit
				} else if mode == "incomplete" {
					last = strings.ReplaceAll(last, "completed", "incomplete")
				}
				up, ws := newCodexWSScriptUpstream(t, append(frames, last)...)
				mr := miniredis.RunT(t)
				_, other := preDeliveryCodexAccount(11)
				_, observe := receiptRule(t)
				f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), newFirstFrameGuardTransport(t, up.URL), "ws", siwcGuardExt(10, "fixture-at", "fixture-rt"), []*domain.Account{other}, observe)
				f.cfg.UpstreamStreamTimeout = time.Second
				pinWSRoute(f.Proxy, 10)
				now := suspendForReview(t, mr, f)
				pinWSRoute(f.Proxy, 10, 11)
				q, flow := wireObserverHarness(t, f.Proxy)
				key, prices := reviewKey(f, ""), reviewPrices(t, f)
				caller := &reviewCaller{}
				client, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder(), skipArms: 1}
				h := &terminalHandle{closes: &w.flushes}
				w.flush = func() error {
					if w.flushes == 1 {
						require.Equal(t, visible, w.Body.String())
						h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
					}
					return nil
				}
				denied := false
				if !ordinary {
					// Hold the actual generated event, not a setter which may not exist.
					plan := codexDirectStreamPlan()
					plan.mapper = func(ev sserelay.Event) ([]byte, bool) {
						if string(ev.Data) == last {
							require.Equal(t, 1, w.flushes)
							denied = true
							if mode == "ingress" {
								cancel()
							} else {
								waitReviewDeadline(t, caller.ctx)
							}
						}
						return ev.Raw, false
					}
					f.callers[domain.FormatOpenAIResponses] = &reviewMappedCaller{p: f.Proxy, plan: plan}
				} else if mode == "ordinary late" {
					f.SetAttemptLogs(retryInterrupt{&f.attempts, func() { waitReviewDeadline(t, caller.ctx) }})
				}
				caller.wrap(f, "")
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(client))
				require.Equal(t, !ordinary, denied)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				f.requireOneReservation(t, 10)
				require.Len(t, ws.framesSnapshot(), 1)
				require.NotNil(t, h.SelectionHandle)
				require.Empty(t, h.stepped)
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Zero(t, es[0].Cost)
				require.Zero(t, key.consumed.Load())
				require.Equal(t, 1, prices.call)
				stage, until, next := reviewRecord(t, hr)
				require.EqualValues(t, 1, stage)
				require.Zero(t, until)
				require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
				obs, edges := flow.snapshot(), collectFlowRows(q)
				require.Zero(t, q.GlobalInflight())
				require.Len(t, obs, 1)
				require.NoError(t, obs[0].Validate())
				require.False(t, obs[0].BusinessFrameSent)
				require.Len(t, edges, 1)
				require.True(t, edges[0].IsTerminal)
				if ordinary {
					require.Len(t, f.attempts.snapshot(), 1)
					require.Equal(t, 429, f.attempts.snapshot()[0].StatusCode)
					require.Equal(t, domain.Err429, es[0].ErrorType)
					requireCommitState(t, es[0], CommitUpstreamResponded)
					require.EqualValues(t, 1, snapshotQualityAttempts(q))
					require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
					if mode == "ordinary" {
						requireProgressError(t, w.Body.String(), visible, "slow down")
						require.EqualValues(t, 2, w.arms.Load())
						require.EqualValues(t, 2, w.clears.Load())
					} else {
						require.Equal(t, visible, w.Body.String())
					}
					return
				}
				require.Empty(t, f.attempts.snapshot())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				require.Zero(t, snapshotQualityAttempts(q))
				require.Equal(t, visible, w.Body.String())
				require.Equal(t, 1, w.flushes)
				require.EqualValues(t, 1, w.arms.Load())
				require.EqualValues(t, 1, w.clears.Load())
				require.True(t, obs[0].Terminal)
				require.EqualValues(t, 20, obs[0].Usage.OutputTokens)
				require.EqualValues(t, 30, es[0].TotalTokens)
				if mode == "ingress" {
					require.Equal(t, 200, es[0].StatusCode)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					require.Equal(t, ResultClientCancel, obs[0].Result)
					requireCommitState(t, es[0], CommitNotSent)
					requireStreamObservation(t, es[0], 1, 0, new(true))
				} else {
					require.Equal(t, 502, es[0].StatusCode)
					require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
					require.Equal(t, ResultFailed, obs[0].Result)
					requireCommitState(t, es[0], CommitUpstreamResponded)
					requireStreamObservation(t, es[0], 64, 0, new(true))
				}
			})
		}
	}
}

func TestReviewGuardWriteCause(t *testing.T) {
	for _, mode := range []string{"live", "writer", "client", "timer", "lag", "parent", "parent lag", "both lag"} {
		t.Run(mode, func(t *testing.T) {
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				return reasoningReply(r, 200, sseData("", t6RespDone)), nil
			})
			f, hr := reviewDeliveryFixture(t, rt, "http", true)
			f.cfg.StreamKeepaliveInterval = 0
			q, tap := wireObserverHarness(t, f.Proxy)
			client, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			switch mode {
			case "parent", "parent lag", "timer":
				limit := 500 * time.Millisecond
				if mode == "timer" {
					limit = 5 * time.Second // gateway wins
				}
				var cancel context.CancelFunc
				client, cancel = context.WithTimeout(client, limit)
				defer cancel()
			case "both lag":
				client = reviewLagContext{client, time.Now().Add(500 * time.Millisecond)}
			}
			caller := &reviewCaller{}
			caller.wrap(f, "")
			var lagged context.Context
			if strings.HasSuffix(mode, "lag") {
				f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
					var cancel context.CancelFunc
					lagged, cancel = lagReviewDone(parent)
					return lagged, cancel
				}
			}
			w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
			w.arm = func(guard time.Time) {
				require.NotNil(t, caller.ctx, "no physical arm before dispatch")
				d, ok := caller.ctx.Deadline()
				require.True(t, ok && guard.Equal(d))
				if limit, ok := client.Deadline(); ok {
					// Check the owner, not which of two timers at D ran first.
					if mode == "timer" {
						require.True(t, d.Before(limit))
					} else {
						require.True(t, d.Equal(limit))
						require.True(t, caller.ctx.Done() == client.Done(), "second cancellation signal at ingress deadline")
					}
				}
			}
			w.flush = func() error {
				switch mode {
				case "writer":
					require.NoError(t, caller.ctx.Err())
					return context.DeadlineExceeded // a borrowed error is not clock evidence
				case "client":
					disconnect()
					return io.ErrClosedPipe
				case "both lag":
					d, _ := client.Deadline()
					<-time.After(time.Until(d)) // neither owner has signaled Done
					require.NoError(t, caller.ctx.Err())
				case "parent", "parent lag":
					waitReviewDeadline(t, client)
				case "timer", "lag":
					waitReviewDeadline(t, caller.ctx)
					require.ErrorIs(t, context.Cause(caller.ctx), errGatewayUpstreamTimeout)
				}
				if lagged != nil {
					require.NoError(t, lagged.Err())
				}
				return nil
			}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(client))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Equal(t, 1, posts)
			require.Equal(t, 1, w.writes)
			require.Equal(t, 1, w.flushes)
			if mode != "client" { // the watcher can interrupt an active block before D
				require.EqualValues(t, 1, w.arms.Load())
			}
			require.Len(t, us, 1)
			require.Zero(t, q.GlobalInflight())
			obs := tap.snapshot()
			for _, o := range obs {
				require.NoError(t, o.Validate())
			}
			stage, _, _ := reviewRecord(t, hr)
			if mode == "live" {
				require.Zero(t, stage)
				require.Empty(t, es)
				require.EqualValues(t, 1, w.clears.Load())
				return
			}
			require.EqualValues(t, 1, stage)
			require.Zero(t, w.clears.Load())
			require.Zero(t, f.sched.RuleEventsSubmitted(), "business bytes reached the client")
			require.Len(t, es, 1)
			if mode == "timer" || mode == "lag" {
				require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
				require.Len(t, obs, 1)
			} else {
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			}
		})
	}
}

// The last delimiter determines whether the already pending Read supplies an
// actual nonempty frame. Refusal vetoes a new POST; a truly idle read can retry.
func TestReviewGuardFrameRefusal(t *testing.T) {
	for _, provider := range []string{"static", "codex"} {
		for _, lane := range rejectionLanes(true)[:2] {
			for _, event := range []string{"delta", "idle"} {
				t.Run(provider+lane.path+"/"+event, func(t *testing.T) {
					var budget atomic.Pointer[h7BudgetCtx]
					posts := 0
					rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						posts++
						if posts > 1 {
							return reasoningReply(r, 200, sseData("", t6RespDone)), nil
						}
						raw := sseData("", t6RespDelta)
						src := io.MultiReader(strings.NewReader(raw[:len(raw)-1]), terminalTail(func() error {
							budget.Load().trigger()
							if event == "idle" {
								return context.DeadlineExceeded
							}
							return io.EOF
						}), strings.NewReader("\n"))
						return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(src)}, nil
					})
					f := newRetryFixture(t, rt, "http", 2, true)
					if provider == "static" {
						f.staticOnly(t, rt, "http://127.0.0.1:1")
					}
					f.streamBudget = replayBudget(&budget)
					q, flow := wireObserverHarness(t, f.Proxy)
					w := lane.serve(f)
					require.Len(t, f.attempts.snapshot(), 1)
					require.Equal(t, string(domain.ErrTimeout), f.attempts.snapshot()[0].ErrorType)
					require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
					require.EqualValues(t, posts, snapshotQualityAttempts(q))
					require.Zero(t, q.GlobalInflight())
					require.Len(t, flow.snapshot(), posts)
					if event == "idle" {
						require.Equal(t, 2, posts)
						require.Equal(t, http.StatusOK, w.Code)
						f.drain(t, 1, 200)
					} else {
						require.Equal(t, 1, posts)
						require.Equal(t, http.StatusBadGateway, w.Code)
						row := f.drain(t, 1, 0)
						require.Equal(t, domain.ErrTimeout, row.ErrorType)
						requireStreamObservation(t, row, 64, 0, new(false))
					}
				})
			}
		}
	}
}

// The gateway wins during the read. A later ingress deadline during Close
// revokes only the independent error write, even before its Done propagates.
func TestReviewFirstWriteExpiredDuringClose(t *testing.T) {
	for _, mode := range []string{"generated", "idle"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ingress := reviewLagContext{t.Context(), time.Now().Add(2 * time.Second)}
				posts := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					posts++
					raw := sseData("", t6RespDone)
					src := io.MultiReader(strings.NewReader(raw[:len(raw)-1]), terminalTail(func() error {
						waitReviewDeadline(t, r.Context())
						require.True(t, time.Now().Before(ingress.d))
						if mode == "idle" {
							return r.Context().Err()
						}
						return io.EOF
					}), strings.NewReader("\n"))
					body := quotaCloseBody{src, func() { <-time.After(time.Until(ingress.d)) }}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
				})
				f := newRetryFixture(t, rt, "http", 1, true)
				f.cfg.UpstreamStreamTimeout = time.Second
				w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ingress))
				require.Equal(t, 1, posts)
				require.NoError(t, ingress.Err())
				require.False(t, time.Now().Before(ingress.d))
				require.Zero(t, w.headers)
				require.Zero(t, w.writes)
				require.Zero(t, w.flushes)
				if mode == "idle" {
					require.Equal(t, domain.ErrTimeout, f.drain(t, 1, 0).ErrorType)
				} else {
					row := f.drain(t, 0, 502)
					require.Equal(t, domain.ErrTimeout, row.ErrorType)
					require.EqualValues(t, 30, row.TotalTokens)
				}
			})
		})
	}
}

// A final delimiter can arrive right as the gateway budget is revoked. A
// previous dispatch's heartbeat needs a safe SSE group, not a fresh header.
func TestReviewFirstWriteExpiredWithoutLease(t *testing.T) {
	for _, provider := range []string{"static", "codex"} {
		for _, previous := range []string{"none", "heartbeat"} {
			t.Run(provider+"/"+previous, func(t *testing.T) {
				var budget atomic.Pointer[h7BudgetCtx]
				posts := 0
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					posts++
					if previous == "heartbeat" && posts == 1 {
						return reasoningReply(r, 200, preDeliveryPingFrame+preDeliveryPreludeFrames), nil
					}
					raw := sseData("", t6RespDone)
					src := io.MultiReader(strings.NewReader(raw[:len(raw)-1]), terminalTail(func() error { budget.Load().trigger(); return io.EOF }), strings.NewReader("\n"))
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(src)}, nil
				})
				f := newRetryFixture(t, rt, "http", 2, true)
				if provider == "static" {
					f.staticOnly(t, rt, "http://127.0.0.1:1")
				}
				f.streamBudget = replayBudget(&budget)
				q, flow := wireObserverHarness(t, f.Proxy)
				w := f.serve(contResponsesReq(retryRequest))
				prior := 0
				if previous == "heartbeat" {
					prior = 1
					require.Equal(t, 200, w.Code)
					requireProgressError(t, w.Body.String(), ": keepalive\n", "Upstream request failed")
				} else {
					require.Equal(t, 502, w.Code)
					require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
				}
				require.Equal(t, prior+1, posts)
				row := f.drain(t, prior, 502)
				require.Equal(t, domain.ErrTimeout, row.ErrorType)
				require.EqualValues(t, 30, row.TotalTokens)
				requireCommitState(t, row, CommitUpstreamResponded)
				requireStreamObservation(t, row, 64, 0, new(true))
				obs := flow.snapshot()
				require.Len(t, obs, posts)
				require.False(t, obs[prior].BusinessFrameSent)
				require.False(t, obs[prior].IsCountedForQuality())
				require.EqualValues(t, prior, snapshotQualityAttempts(q))
				require.Zero(t, q.GlobalInflight())
			})
		}
	}
}

func TestReviewFirstWriteExpiredDroppedSource(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		tail         error
	}{
		{"completed", "completed", nil}, {"metadata", "metadata", nil},
		{"teardown", "completed", io.ErrUnexpectedEOF}, {"canceled read", "completed", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				if posts > 1 {
					return reasoningReply(r, 200, sseData("", t6RespDone)), nil
				}
				// No target frame, no usage, no attempted write. Only the complete
				// source event distinguishes a generated result from a retryable idle.
				raw := sseData("message", `{"type":"response.`+tc.source+`","response":{}}`)
				prefix, last, tail := raw, "", tc.tail // spent budget during the next Read
				if tail == nil {                       // spent budget waiting for the last delimiter
					prefix, last, tail = raw[:len(raw)-1], "\n", io.EOF
				}
				body := io.MultiReader(strings.NewReader(prefix), terminalTail(func() error {
					waitReviewDeadline(t, r.Context())
					return tail
				}), strings.NewReader(last))
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
			})
			f, _ := reviewDeliveryFixture(t, rt, "http", true)
			_, tap := wireObserverHarness(t, f.Proxy)
			w := rejectionLanes(true)[1].serve(f)
			if tc.source == "metadata" {
				require.Equal(t, 2, posts)
				require.Contains(t, w.Body.String(), "[DONE]")
				require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
				return
			}
			require.Equal(t, 1, posts)
			require.Equal(t, 502, w.Code)
			require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, w.Body.String())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			obs := tap.snapshot()
			require.Len(t, obs, 1)
			require.True(t, obs[0].Terminal)
			require.NoError(t, obs[0].Validate())
			requireCommitState(t, f.drain(t, 0, 502), CommitUpstreamResponded)
		})
	}
}
