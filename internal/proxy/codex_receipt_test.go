// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

func receiptRule(t *testing.T) (*recordingHealthSink, domain.Rule) {
	t.Helper()
	sink, previous := new(recordingHealthSink), testRuleSink
	testRuleSink = sink
	t.Cleanup(func() { testRuleSink = previous })
	return sink, domain.Rule{Name: "observe", Enabled: true, Priority: 1,
		Then: domain.RuleThen{Throttle: &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: new(int64(1000))}}}
}

// Only replace the POST transport. The SDK must send a real business create,
// receive 1009 before the first text and perform its own lazy fallback.
func receiptReplica(t *testing.T, post func(*http.Request) *http.Response, rules ...domain.Rule) (*retryFixture, *healthReadback, *miniredis.Miniredis, *codexWSUpstream) {
	t.Helper()
	up, ws := newCodexWSCloseUpstream(t, websocket.StatusMessageTooBig)
	upgrade := newFirstFrameGuardTransport(t, up.URL)
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return upgrade.RoundTrip(r)
		}
		defer r.Body.Close()
		require.Equal(t, http.MethodPost, r.Method)
		return post(r), nil
	})
	mr := miniredis.RunT(t)
	_, other := preDeliveryCodexAccount(11)
	other.Template.CodexResponsesTransport = domain.CodexResponsesTransportWS
	f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "ws", codexPATExt(10, "fixture"), []*domain.Account{other}, rules...)
	pinWSRoute(f.Proxy, 10, 11)
	return f, hr, mr, ws
}

// Inspect the actual handoff, before the pipeline folds 402 into quota's 429.
type receiptCaller struct {
	UpstreamCaller
	codes    []int
	errs     []error
	receipts []streamReturn
}

func (c *receiptCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	return c.CallWithDelivery(ctx, w, r, id, group, start, sel, cred, body, stream, responseDelivery{})
}

func (c *receiptCaller) CallWithDelivery(ctx context.Context, w http.ResponseWriter, r *http.Request, id string, group int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool, delivery responseDelivery) (int, []byte, bool, error) {
	code, raw, handled, err := callUpstream(c.UpstreamCaller, ctx, w, r, id, group, start, sel, cred, body, stream, delivery)
	if delivery.scope != nil && delivery.scope.handoff != nil {
		c.receipts = append(c.receipts, delivery.scope.handoff.stream)
	}
	c.codes = append(c.codes, code)
	c.errs = append(c.errs, err)
	return code, raw, handled, err
}

// Return a live snapshot to Relay.normalize; only then signal the budget.
// In contrast, triggering inside the POST Close masks that same read.
type lateReceiptBudget struct {
	*h7BudgetCtx
	closed, fired atomic.Bool
}

func (b *lateReceiptBudget) Err() error {
	err := b.h7BudgetCtx.Err()
	if err == nil && b.closed.CompareAndSwap(true, false) {
		b.trigger()
		b.fired.Store(true)
	}
	return err
}

func TestCodexReceiptFallback(t *testing.T) {
	t.Run("ordinary_429_masked", func(t *testing.T) {
		var budget atomic.Pointer[h7BudgetCtx]
		posts := 0
		f, hr, _, ws := receiptReplica(t, func(r *http.Request) *http.Response {
			posts++
			if posts == 2 {
				return reasoningReply(r, 200, sseData("", t6RespDone))
			}
			resp := reasoningReply(r, 429, `{"error":{"code":"rate_limit_exceeded"}}`)
			resp.Body = quotaCloseBody{resp.Body, budget.Load().trigger}
			return resp
		})
		f.streamBudget = replayBudget(&budget)
		w := f.serve(contResponsesReq(retryRequest))
		require.Equal(t, 2, posts)
		require.Len(t, ws.framesSnapshot(), 2)
		require.Equal(t, 200, w.Code)
		require.EqualValues(t, 11, f.drain(t, 1, 200).AccountID)
		require.Equal(t, 429, f.attempts.snapshot()[0].StatusCode)
		require.Empty(t, hr.statesFor(t, 10))
	})
	for _, tc := range []struct {
		mode, hint    string
		status, calls int
	}{
		{"masked", "", 402, 1}, {"masked", "", 429, 1}, {"masked", "37", 429, 1}, {"masked", "0", 429, 1},
		{"live", "", 402, 1}, {"live", "", 429, 2}, {"late", "", 402, 1}, {"late", "", 429, 2},
		{"review", "", 402, 1}, {"expired", "", 429, 1}, {"replaced", "", 429, 1},
	} {
		for _, lane := range rejectionLanes(true)[:2] {
			t.Run(fmt.Sprintf("%s/%d/hint=%s%s", tc.mode, tc.status, tc.hint, lane.path), func(t *testing.T) {
				var budget atomic.Pointer[h7BudgetCtx]
				var late *lateReceiptBudget
				var posts atomic.Int32
				var before map[string]string
				var onClose func()
				var handles []*terminalHandle
				caller := &reviewCaller{}
				f, hr, mr, ws := receiptReplica(t, func(r *http.Request) *http.Response {
					posts.Add(1)
					resp := reasoningReply(r, tc.status, codexWSQuotaNoStatusFrame)
					if tc.hint != "" {
						resp.Header.Set("Retry-After", tc.hint)
					}
					reader := strings.NewReader(codexWSQuotaNoStatusFrame)
					resp.Body = quotaCloseBody{reader, func() {
						require.Zero(t, reader.Len(), "POST rejection was not completely read")
						// The pipeline reports against the original selection, not this caller's copy.
						h := &terminalHandle{SelectionHandle: caller.sel.Handle, closes: new(int)}
						caller.sel.Handle = h
						handles = append(handles, h)
						onClose()
					}}
					return resp
				})
				caller.wrap(f, lane.dir)
				handoff := &receiptCaller{UpstreamCaller: caller.UpstreamCaller}
				caller.UpstreamCaller = handoff
				q, flow := wireObserverHarness(t, f.Proxy)
				warn := newRejectWarnFixture(t)
				warn.attach(f.Proxy)
				masked := tc.mode != "live" && tc.mode != "late"
				if masked {
					f.streamBudget = replayBudget(&budget)
				} else if tc.mode == "late" {
					f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
						late = &lateReceiptBudget{h7BudgetCtx: newH7BudgetCtx(parent)}
						return late, late.trigger
					}
				}
				review := masked && tc.mode != "masked"
				now := time.Now().Truncate(time.Millisecond)
				if review {
					pinWSRoute(f.Proxy, 10)
					now = suspendForReview(t, mr, f)
					pinWSRoute(f.Proxy, 10, 11)
					if lane.dir == "" {
						lane.body = retryRequest // new generation, not a reasoning follow-up
					}
				} else {
					mr.SetTime(now)
				}
				onClose = func() {
					switch tc.mode {
					case "live":
						return
					case "late":
						late.closed.Store(true)
						return
					case "expired", "replaced":
						stage, until, _ := reviewRecord(t, hr)
						require.EqualValues(t, 1, stage)
						require.Greater(t, until, now.UnixMilli())
						var err error
						before, err = hr.client.HGetAll(t.Context(), "c3api:health:quota").Result()
						require.NoError(t, err)
						if tc.mode == "expired" {
							mr.SetTime(time.UnixMilli(until))
						} else {
							f.accounts[0] = new(*f.accounts[0])
							f.accounts[0].IdentityRevision++
							f.reload(t)
						}
					}
					budget.Load().trigger()
				}
				evals := 0
				hr.client.AddHook(&filesAfterEval{after: func() error { evals++; return nil }})
				started := time.Now()
				w := lane.serve(f)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				obs, attempts := flow.snapshot(), f.attempts.snapshot()
				t.Logf("status=%d prewarm=%d create=%d POST=%d dispatch=%d rules=%d", w.Code, len(ws.prewarmsSnapshot()), len(ws.framesSnapshot()), posts.Load(), len(obs), f.sched.RuleEventsSubmitted())
				require.Equal(t, 429, w.Code)
				require.JSONEq(t, `{"error":{"type":"rate_limit_error","message":"Rate limit exceeded. Please try again later."}}`, w.Body.String())
				if tc.hint == "37" {
					seconds, err := strconv.Atoi(w.Header().Get("Retry-After"))
					require.NoError(t, err)
					require.LessOrEqual(t, seconds, 37)
					require.GreaterOrEqual(t, seconds, 37-int(time.Since(started).Seconds()))
				} else {
					require.Empty(t, w.Header().Values("Retry-After"))
				}
				require.EqualValues(t, tc.calls, posts.Load())
				require.Len(t, ws.prewarmsSnapshot(), tc.calls)
				require.Len(t, ws.framesSnapshot(), tc.calls)
				require.Len(t, handles, tc.calls)
				require.Len(t, handoff.codes, tc.calls)
				if lane.dir == "" {
					require.Len(t, handoff.receipts, tc.calls)
				} else {
					require.Empty(t, handoff.receipts, "conversion owns its writer")
				}
				require.Len(t, obs, tc.calls)
				require.Len(t, attempts, tc.calls)
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Equal(t, 429, es[0].StatusCode)
				require.Equal(t, domain.Err429, es[0].ErrorType)
				require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
				requireCommitState(t, es[0], CommitUpstreamResponded)
				var signals domain.StreamSignals
				if masked || late != nil {
					signals = 64
				}
				requireStreamObservation(t, es[0], signals, 0, new(false))
				require.NotContains(t, fmt.Sprint(warn.records(t)), inbandQuotaMsg)
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, f.sched.RuleEventsSubmitted())
				for i, o := range obs {
					require.NoError(t, o.Validate())
					require.EqualValues(t, 10+i, o.AccountID)
					require.EqualValues(t, 1+i, o.Ordinal)
					require.Equal(t, ResultFailed, o.Result)
					require.False(t, o.RevisedInput || o.BusinessFrameSent || o.AccountFatal)
					require.EqualValues(t, 429, o.HTTPStatus)
					require.Equal(t, domain.ResponsesQuotaMessage, *attempts[i].ErrorMessage)
					require.Empty(t, handles[i].stepped)
					require.Equal(t, tc.status, handoff.codes[i])
					require.False(t, currentCorrection(handoff.errs[i]).Available())
					cause, advice := unwrapRecoveryEvidence(handoff.errs[i])
					require.IsType(t, &quotaRefusal{}, cause)
					if lane.dir == "" {
						require.Zero(t, advice, "direct advice travels only on the receipt")
						ret := handoff.receipts[i]
						require.Equal(t, routeUncommitted, ret.route)
						require.Zero(t, ret.correction)
						advice = ret.evidence
					}
					require.Equal(t, recoveryEvidence{veto: masked}, advice, "quota hint is for the final response only")
					require.Equal(t, 429, attempts[i].StatusCode)
					require.Equal(t, string(domain.Err429), attempts[i].ErrorType)
				}
				if late != nil {
					require.True(t, late.fired.Load())
				}
				if tc.calls == 1 {
					f.requireOneReservation(t, 10)
				}
				if before != nil {
					after, err := hr.client.HGetAll(t.Context(), "c3api:health:quota").Result()
					require.NoError(t, err)
					require.Equal(t, before, after, "stale review must not advance or extend any lease")
					return
				}
				stage, until, next := reviewRecord(t, hr)
				require.Zero(t, until)
				if review {
					require.Equal(t, 2, evals, "one review claim, one report")
					require.EqualValues(t, 2, stage)
					require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
				} else {
					require.Equal(t, tc.calls, evals, "one report for each transport rejection")
					require.EqualValues(t, 1, stage)
					require.Equal(t, now.Add(10*time.Minute).UnixMilli(), next)
				}
				hr.requireQuota(t, 10, 7) // Sync runs additional scripts, after the dispatch count
			})
		}
	}
}

func (f *rejectWarnFixture) requireReceiptWriteWarn(t *testing.T, id string, writer bool) {
	t.Helper()
	records := f.records(t)
	if !writer {
		require.Empty(t, records)
		return
	}
	require.Len(t, records, 1)
	r := records[0]
	require.Equal(t, "stream interrupted", r["msg"])
	require.Equal(t, "warn", r["level"])
	require.Equal(t, id, r["request_id"])
	require.Equal(t, []any{"downstream_io_error"}, r["signals"])
	require.Len(t, r, 6)
	require.Contains(t, r, "ts")
	require.Contains(t, r, "caller")
	text := fmt.Sprint(r)
	for _, private := range []string{inbandQuotaMsg, "sk-upstream", "private-marker", "upstream stream aborted", "downstream write failed",
		domain.ResponsesQuotaMessage, os.ErrDeadlineExceeded.Error(), context.Canceled.Error()} {
		require.NotContains(t, text, private)
	}
}

// Even a real refusal borrowed from another exchange cannot authorize quota
// just because this body also took the lazy fallback. Test both sides of the
// relay boundary: the caller sees a writer error; a callback never emits a read cause.
func TestCodexReceiptBorrowed(t *testing.T) {
	original, _, _, _ := receiptReplica(t, func(r *http.Request) *http.Response {
		return reasoningReply(r, 402, codexWSQuotaNoStatusFrame)
	})
	body, prior := original.streamFailure(t, "ws")
	require.NotEmpty(t, sdkbridge.ResponsesReadRejection(body, prior).QuotaReason)
	for _, tc := range []struct {
		name string
		err  error
	}{{"bare", prior}, {"wrapped", fmt.Errorf("writer private-marker: %w", prior)}} {
		t.Run(tc.name, func(t *testing.T) {
			delta := sseData("", t6RespDelta)
			f, hr, _, ws := receiptReplica(t, func(r *http.Request) *http.Response {
				return reasoningReply(r, 200, delta+sseData("", t6RespDone))
			})
			warn := newRejectWarnFixture(t)
			warn.attach(f.Proxy)
			w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), onTail: func() error { return tc.err }}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Len(t, ws.framesSnapshot(), 1)
			require.Equal(t, delta, w.Body.String())
			require.Len(t, us, 1)
			require.Len(t, es, 1)
			require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Empty(t, hr.statesFor(t, 10))
			require.Equal(t, msgClientAbortedBeforeDone, *es[0].ErrorMessage)
			requireStreamObservation(t, es[0], 4, len(delta), new(true))
			warn.requireReceiptWriteWarn(t, es[0].RequestID, true)
		})
		t.Run(tc.name+" callback", func(t *testing.T) {
			f, _, _, _ := receiptReplica(t, func(r *http.Request) *http.Response { return reasoningReply(r, 200, sseData("", t6RespDelta)) })
			sel, _ := f.hold(t, domain.FormatOpenAIResponses)
			defer sel.Handle.Release()
			cred := sel.Handle.Credential()
			prep, call, err := f.codexRequestPrep(t.Context(), sel, &cred, []byte(retryRequest))
			require.NoError(t, err)
			resp, err := f.codex.StreamBodyCall(t.Context(), prep, sel.Egress, call, "ws")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.True(t, sdkbridge.ManagedWSBody(resp.Body))
			result := sserelay.RelayWithResult(t.Context(), httptest.NewRecorder(), resp.Body, sserelay.Config{
				ProcessFrame: func(sserelay.Event, sserelay.FrameState) ([]byte, sserelay.FrameAction, error) {
					return nil, sserelay.Drop, tc.err
				},
			})
			require.False(t, sdkbridge.ManagedWSBody(resp.Body))
			require.ErrorIs(t, result.Err, tc.err)
			require.NoError(t, result.ReadErr)
			require.False(t, result.ReadMasked)
		})
	}
}

// Observe a real disarm (after FlushError and the in-flight CAS), never infer
// it from a Flush callback. A one-byte pipe read proves an interrupted Write
// has started and still has bytes outstanding.
type receiptPulse struct {
	*reviewReceiptWriter
	conn     net.Conn
	ready    atomic.Bool
	write    func([]byte) (int, error)
	disarmed func()
	err      error
}

func (w *receiptPulse) SetWriteDeadline(d time.Time) error {
	if err := w.conn.SetWriteDeadline(d); err != nil {
		return err
	}
	if err := w.reviewReceiptWriter.SetWriteDeadline(d); err != nil {
		return err
	}
	if d.IsZero() && w.ready.Load() && w.disarmed != nil {
		w.disarmed()
	}
	return nil
}

func (w *receiptPulse) Write(b []byte) (int, error) {
	if !w.ready.Load() || w.write == nil {
		return w.reviewReceiptWriter.Write(b)
	}
	w.writes++
	n, err := w.write(b)
	w.err = err
	return n, err
}

func TestCodexReceiptHeartbeat(t *testing.T) {
	t.Run("unconsumed", func(t *testing.T) {
		tail := strings.NewReader(sseData("", codexWSQuotaNoStatusFrame))
		f, hr, _, ws := receiptReplica(t, func(r *http.Request) *http.Response {
			resp := reasoningReply(r, 200, "")
			resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(preDeliveryPingFrame), tail))
			return resp
		})
		w := &flushFailWriter{ResponseRecorder: httptest.NewRecorder(), err: os.ErrDeadlineExceeded}
		AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
		require.Equal(t, ": keepalive\n", w.Body.String())
		require.EqualValues(t, tail.Size(), tail.Len())
		require.Len(t, ws.framesSnapshot(), 1)
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		f.requireReleased(t)
		require.Empty(t, us)
		require.Len(t, es, 1)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		require.Empty(t, hr.statesFor(t, 10))
		require.Zero(t, f.sched.RuleEventsSubmitted())
	})
	for _, status := range []int{402, 429} {
		for _, mode := range []string{"flushed", "blocked", "client", "writer"} {
			t.Run(fmt.Sprintf("%d/%s", status, mode), func(t *testing.T) {
				client, cancel := context.WithCancel(t.Context())
				defer cancel()
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				watchdog := time.AfterFunc(8*time.Second, func() { _ = peer.Close() })
				defer watchdog.Stop()
				var budget atomic.Pointer[h7BudgetCtx]
				var posts atomic.Int32
				w := &receiptPulse{reviewReceiptWriter: &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}, conn: conn}
				switch mode {
				case "flushed":
					w.disarmed = func() { budget.Load().trigger() }
				case "writer":
					w.write = func([]byte) (int, error) {
						return 0, fmt.Errorf("private-marker sk-upstream: %w", os.ErrDeadlineExceeded)
					}
				default:
					w.write = conn.Write
				}
				sink, observe := receiptRule(t)
				f, hr, mr, ws := receiptReplica(t, func(r *http.Request) *http.Response {
					posts.Add(1)
					resp := reasoningReply(r, status, codexWSQuotaNoStatusFrame)
					reader := strings.NewReader(codexWSQuotaNoStatusFrame)
					resp.Body = quotaCloseBody{reader, func() {
						require.Zero(t, reader.Len())
						w.ready.Store(true)
						if mode == "blocked" || mode == "client" {
							var first [1]byte
							_, err := io.ReadFull(peer, first[:])
							require.NoError(t, err)
							require.Equal(t, byte(':'), first[0])
							if mode == "client" {
								cancel()
							} else {
								budget.Load().trigger()
							}
						}
						select {
						case <-r.Context().Done():
						case <-time.After(5 * time.Second):
							t.Fatal("heartbeat did not cancel the outstanding fallback")
						}
					}}
					return resp
				}, observe)
				pinWSRoute(f.Proxy, 10)
				now := suspendForReview(t, mr, f)
				pinWSRoute(f.Proxy, 10, 11)
				q, flow := wireObserverHarness(t, f.Proxy)
				warn := newRejectWarnFixture(t)
				warn.attach(f.Proxy)
				caller := &reviewCaller{}
				caller.wrap(f, "")
				// Leave QuotaSource intact until the real report has used its lease.
				h := &terminalHandle{closes: new(int)}
				evals := 0
				hr.client.AddHook(&filesAfterEval{after: func() error {
					evals++
					if evals == 2 {
						h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
					}
					return nil
				}})
				if mode == "flushed" || mode == "blocked" {
					f.streamBudget = replayBudget(&budget)
				}
				f.cfg.StreamKeepaliveInterval = 25 * time.Millisecond
				AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(client))
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				f.requireReleased(t)
				require.Len(t, ws.prewarmsSnapshot(), 1)
				require.Len(t, ws.framesSnapshot(), 1)
				require.EqualValues(t, 1, posts.Load())
				require.Empty(t, f.attempts.snapshot())
				require.Empty(t, us)
				require.Len(t, es, 1)
				require.Equal(t, 200, w.Code)
				require.Zero(t, w.headers, "no second status")
				require.Empty(t, w.Header().Values("Retry-After"))
				require.Equal(t, strings.Repeat(": keepalive\n", w.flushes), w.Body.String())
				require.EqualValues(t, w.flushes, w.clears.Load(), "never clear a bad deadline")
				arms := w.writes
				if mode == "blocked" || mode == "client" {
					arms++ // watcher interrupts exactly the outstanding pipe write
				}
				require.EqualValues(t, arms, w.arms.Load(), "never re-arm after a write failure")
				require.Zero(t, q.GlobalInflight())
				require.Zero(t, rejectedOf(NewDispatchObserverStats(f.Proxy)))
				obs := flow.snapshot()
				f.sched.FlushRules()
				events := sink.eventsFor(10)
				stage, until, next := reviewRecord(t, hr)
				t.Logf("status=%d error=%s rules=%d stage=%d", es[0].StatusCode, es[0].ErrorType, len(events), stage)
				if mode == "flushed" {
					require.NoError(t, w.err)
					require.Positive(t, w.flushes)
					require.Equal(t, w.flushes, w.writes)
					require.Equal(t, 429, es[0].StatusCode)
					require.Equal(t, domain.Err429, es[0].ErrorType)
					require.Equal(t, domain.ResponsesQuotaMessage, *es[0].ErrorMessage)
				} else {
					require.ErrorIs(t, w.err, os.ErrDeadlineExceeded)
					require.Equal(t, w.flushes+1, w.writes)
				}
				if mode == "blocked" {
					require.Zero(t, es[0].StatusCode)
					require.Equal(t, domain.ErrTimeout, es[0].ErrorType)
					require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
					require.Len(t, events, 1)
					require.Equal(t, rule.KindTimeout, events[0].kind)
					require.Nil(t, events[0].status)
				} else {
					require.Zero(t, f.sched.RuleEventsSubmitted())
					require.Empty(t, events)
				}
				if mode == "client" || mode == "writer" {
					require.Equal(t, 200, es[0].StatusCode)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					requireCommitState(t, es[0], CommitNotSent)
					require.Zero(t, snapshotQualityAttempts(q))
					if mode == "client" {
						require.Len(t, obs, 1)
						require.Equal(t, ResultClientCancel, obs[0].Result)
					} else {
						require.NoError(t, client.Err())
						require.Empty(t, obs, "self-canceled writer abandons its pin")
						require.Equal(t, msgClientAbortedBeforeDone, *es[0].ErrorMessage)
					}
				} else {
					require.ErrorIs(t, context.Cause(budget.Load()), errGatewayUpstreamTimeout)
					requireCommitState(t, es[0], CommitUpstreamResponded)
					require.Len(t, obs, 1)
					require.Equal(t, ResultFailed, obs[0].Result)
				}
				f.requireOneReservation(t, 10)
				require.Equal(t, 2, evals, "one review claim, one report")
				require.NotNil(t, h.SelectionHandle)
				require.Empty(t, h.stepped)
				require.EqualValues(t, 2, stage)
				require.Zero(t, until)
				require.Equal(t, now.Add(5*time.Hour).UnixMilli(), next)
				mask := map[string]domain.StreamSignals{"flushed": 64, "blocked": 64 | 4, "client": 1 | 4, "writer": 4}
				requireStreamObservation(t, es[0], mask[mode], 0, new(false))
				warn.requireReceiptWriteWarn(t, es[0].RequestID, mode == "writer")
			})
		}
	}
}
