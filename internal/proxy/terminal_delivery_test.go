// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func terminalReadError(raw string) io.Reader {
	return iotest.DataErrReader(io.MultiReader(strings.NewReader(raw), iotest.ErrReader(io.ErrUnexpectedEOF)))
}

// Only the upstream transport is synthetic. Check both sides of the relay's
// ownership boundary even when the client never saw the last frame.
func terminalFixture(t *testing.T, provider string, src io.Reader) (*retryFixture, *healthReadback, *int) {
	t.Helper()
	return terminalCloseFixture(t, provider, src, nil)
}

func terminalCloseFixture(t *testing.T, provider string, src io.Reader, onClose func(context.Context)) (*retryFixture, *healthReadback, *int) {
	t.Helper()
	calls, closes := 0, 0
	rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		calls++
		body := quotaCloseBody{src, func() {
			closes++
			if onClose != nil {
				require.Equal(t, http.MethodPost, r.Method)
				onClose(r.Context())
			}
		}}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
	})
	t.Cleanup(func() { require.Equal(t, 1, calls); require.Equal(t, 1, closes) })
	if provider == "review" {
		mr := miniredis.RunT(t)
		f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), rt, "http", codexPATExt(10, "fixture"), nil)
		suspendForReview(t, mr, f)
		return f, hr, &closes
	}
	f := newRetryFixture(t, rt, "http", 2, true)
	switch provider {
	case "static":
		f.staticOnly(t, rt, "http://127.0.0.1:1")
	case "bps":
		account := "upstream-bps"
		_, f.accounts[1] = preDeliveryBPSAccount(2, &domain.AccountExt{
			AccountID: 2, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON),
			CodexAccountID: &account, CodexOAuthToken: new(preDeliveryBPSJWT(account)), CodexOAuthRefreshToken: new("rt-bps"),
		})
		f.reload(t)
		_, rdb := newTestGateRedis(t)
		f.bps = sdkbridge.NewBPSWithTable(rdb, f.bpsTable, nil)
		t.Cleanup(func() { _ = f.bps.Close() })
		pinWSRoute(f.Proxy, 2)
	}
	return f, nil, &closes
}

func TestResponsesTerminalDelivery(t *testing.T) {
	delta, done := sseData("", t6RespDelta), sseData("", t6RespDone)
	for _, provider := range []string{"static", "bps", "review"} {
		for _, lane := range rejectionLanes(true) {
			if provider == "bps" && lane.dir != "" {
				continue // direct only
			}
			modes := []string{"same", "split", "clean", "only", "prelude", "partial", "payload"}
			if provider == "static" {
				modes = append(modes, "sentinel same", "sentinel split", "sentinel clean", "sentinel resample")
			}
			for _, mode := range modes {
				if lane.dir != "" && (mode == "payload" || mode == "prelude") {
					continue // only passthrough has the payload gate and prelude hold
				}
				t.Run(provider+lane.path+"/"+mode, func(t *testing.T) {
					raw := delta + done
					if strings.HasPrefix(mode, "sentinel ") {
						raw += "data: [DONE]\n\n"
					}
					var src io.Reader
					wantOutput := 20
					switch strings.TrimPrefix(mode, "sentinel ") {
					case "resample": // static accounting keeps the last real source usage
						raw += strings.Replace(done, `"output_tokens":20`, `"output_tokens":21`, 1)
						wantOutput = 21
					case "split":
						src = io.MultiReader(strings.NewReader(raw), iotest.ErrReader(io.ErrUnexpectedEOF))
					case "clean":
						src = iotest.DataErrReader(strings.NewReader(raw))
					case "only":
						raw = done
					case "prelude":
						raw = sseData("", t6RespCreated) + done + "data: [DONE]\n\n"
					case "partial":
						src = terminalReadError(raw + "event: error\ndata: unfinished")
					case "payload":
						src = strings.NewReader(raw + sseData("error", `{"type":"error","message":"private-marker"}`))
					}
					if src == nil {
						src = terminalReadError(raw)
					}
					f, hr, _ := terminalFixture(t, provider, src)
					var body string
					if lane.dir == "" && hr != nil {
						var readErr error
						body, readErr = pressureH1(t, f.Proxy, http.StatusOK, nil)
						require.NoError(t, readErr)
					} else {
						w := lane.serve(f)
						require.Equal(t, 200, w.Code)
						body = w.Body.String()
					}
					switch lane.dir {
					case "":
						if provider == "bps" {
							// The SDK normalizes SSE names and JSON order and consumes [DONE].
							want, got := sseFrames(t, raw), sseFrames(t, body)
							require.Len(t, got, len(want))
							for i := range want {
								require.JSONEq(t, want[i].Raw, got[i].Raw)
							}
						} else {
							require.Equal(t, raw, body)
						}
					case domain.ProtocolConvertChatToResp:
						require.Equal(t, 1, strings.Count(body, "data: [DONE]"), body)
					case domain.ProtocolConvertMessToResp:
						require.Equal(t, 1, strings.Count(body, "event: message_stop"), body)
						require.NotContains(t, body, "[DONE]")
					case domain.ProtocolConvertGeminiToResp:
						if !strings.Contains(lane.path, "alt=sse") {
							require.True(t, json.Valid([]byte(body)), body)
						} else {
							require.NotEmpty(t, sseFrames(t, body))
						}
						require.Equal(t, 1, strings.Count(body, `"finishReason":"STOP"`), body)
					}
					require.NotContains(t, body, `"error"`)
					if hr != nil {
						stage, until, _ := reviewRecord(t, hr)
						require.Zero(t, stage)
						require.Zero(t, until)
					}
					row := f.drain(t, 0, 200)
					requireCommitState(t, row, CommitResponseStarted)
					require.EqualValues(t, wantOutput, row.OutputTokens)
				})
			}
		}
	}
}

// Returning from a later Read proves the relay already drained the first batch.
type terminalTail func() error

func (r terminalTail) Read([]byte) (int, error) { return 0, r() }

func TestResponsesTerminalDeadlineOwner(t *testing.T) {
	for _, provider := range []string{"static", "review"} {
		for _, lane := range rejectionLanes(true)[:2] {
			for _, owner := range []string{"ingress", "gateway", "reader"} {
				t.Run(provider+lane.path+"/"+owner, func(t *testing.T) {
					caller := &reviewCaller{}
					h := &terminalHandle{}
					ctx := t.Context()
					src := io.MultiReader(strings.NewReader(sseData("", t6RespDone)), terminalTail(func() error {
						h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
						switch owner {
						case "ingress":
							waitReviewDeadline(t, ctx)
						case "gateway":
							waitReviewDeadline(t, caller.ctx)
							require.ErrorIs(t, context.Cause(caller.ctx), errGatewayUpstreamTimeout)
						case "reader":
							require.NoError(t, caller.ctx.Err())
						}
						return context.DeadlineExceeded
					}))
					f, hr, closes := terminalFixture(t, provider, src)
					h.closes = closes
					q, flow := wireObserverHarness(t, f.Proxy)
					reviewPrices(t, f)
					quota := reviewKey(f, lane.dir)
					before := quota.consumed.Load()
					caller.wrap(f, lane.dir)
					if owner == "ingress" {
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, 500*time.Millisecond)
						defer cancel()
					} else if owner == "gateway" {
						f.cfg.UpstreamStreamTimeout = 500 * time.Millisecond
						if hr == nil {
							f.streamBudget = func(parent context.Context) (context.Context, context.CancelFunc) {
								var cancel context.CancelFunc
								caller.ctx, cancel = context.WithTimeoutCause(parent, 500*time.Millisecond, errGatewayUpstreamTimeout)
								return caller.ctx, cancel
							}
						}
					}
					r := httptest.NewRequestWithContext(ctx, http.MethodPost, lane.path, strings.NewReader(lane.body))
					r.Header.Set("Authorization", "Bearer ck-1")
					w := f.serve(r)
					require.NotNil(t, h.SelectionHandle)
					if lane.dir == "" {
						require.Equal(t, sseData("", t6RespDone), w.Body.String())
					} else {
						require.NotContains(t, w.Body.String(), `"error"`)
						require.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"))
					}
					us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
					f.requireReleased(t)
					require.Empty(t, f.attempts.snapshot())
					require.Len(t, us, 1)
					require.EqualValues(t, 30, us[0].TotalTokens)
					require.Positive(t, us[0].Cost)
					require.Equal(t, us[0].Cost, quota.consumed.Load()-before)
					requireCommitState(t, us[0], CommitResponseStarted)
					obs := flow.snapshot()
					require.Len(t, obs, 1)
					require.NoError(t, obs[0].Validate())
					require.Zero(t, q.GlobalInflight())
					if owner == "ingress" {
						require.Equal(t, ResultClientCancel, obs[0].Result)
						require.Zero(t, snapshotQualityAttempts(q))
						require.Empty(t, h.stepped)
						require.Zero(t, f.sched.RuleEventsSubmitted())
						require.Len(t, es, 1)
						require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					} else {
						require.Equal(t, ResultSuccess, obs[0].Result)
						require.Empty(t, es)
						if hr != nil {
							require.Equal(t, []int{1}, h.stepped)
						}
					}
					if hr != nil {
						stage, until, _ := reviewRecord(t, hr)
						require.Zero(t, until)
						require.Equal(t, owner == "reader", stage == 0)
					}
				})
			}
		}
	}
}

// A successful terminal flush proves delivery, not that ingress survives Close.
// Expiring the gateway child first must not hide the later request signal.
func TestResponsesTerminalCloseOwner(t *testing.T) {
	raw := sseData("", t6RespDelta) + sseData("", t6RespDone)
	terminal := map[domain.ProtocolConvert]string{
		"":                                 `"type":"response.completed"`,
		domain.ProtocolConvertChatToResp:   "data: [DONE]",
		domain.ProtocolConvertMessToResp:   "event: message_stop",
		domain.ProtocolConvertGeminiToResp: `"finishReason":"STOP"`,
	}
	type closeCase struct {
		name          string
		read, ingress error
		gateway       bool
		wantAbort     domain.StreamSignals
	}
	run := func(t *testing.T, provider string, lane rejectionLane, tc closeCase, suffix string) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		caller, h := &reviewCaller{}, &terminalHandle{}
		w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
		var wire string
		// Install the Step spy after the real review lookup, before a rejection
		// can stop the reader. It must arrive in the read after the terminal.
		tail := strings.NewReader(suffix)
		src := io.MultiReader(strings.NewReader(raw), terminalTail(func() error {
			require.Equal(t, 2, w.flushes)
			h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
			return tc.read
		}), tail)
		if suffix != "" && (provider != "static" || lane.dir == "") {
			// The direct payload gate and SDK reject here; a mapper alone can drop it.
			src = io.MultiReader(src, terminalTail(func() error {
				t.Fatal("read past the rejection")
				return io.EOF
			}))
		}
		f, hr, closes := terminalCloseFixture(t, provider, src, func(budget context.Context) {
			require.Zero(t, tail.Len(), "suffix was not read")
			require.NoError(t, budget.Err())
			require.Equal(t, 2, w.flushes)
			wire = w.Body.String()
			require.Contains(t, wire, "Hello")
			require.Equal(t, 1, strings.Count(wire, terminal[lane.dir]), wire)
			require.NotContains(t, wire, `"error"`)
			if tc.gateway {
				waitReviewDeadline(t, budget)
				require.ErrorIs(t, context.Cause(budget), errGatewayUpstreamTimeout)
			}
			require.NoError(t, ctx.Err())
			switch tc.ingress {
			case context.Canceled:
				cancel()
			case context.DeadlineExceeded:
				<-ctx.Done()
			}
			require.Equal(t, tc.ingress, ctx.Err())
		})
		if tc.gateway {
			f.cfg.UpstreamStreamTimeout = 100 * time.Millisecond
		}
		h.closes = closes
		caller.wrap(f, lane.dir)
		q, flow := wireObserverHarness(t, f.Proxy)
		reviewPrices(t, f)
		quota := reviewKey(f, lane.dir)
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, lane.path, strings.NewReader(lane.body))
		r.Header.Set("Authorization", "Bearer ck-1")
		AIRouter(f.Proxy).ServeHTTP(w, r)
		require.NotNil(t, h.SelectionHandle)
		require.Equal(t, 200, w.Code)
		require.Equal(t, wire, w.Body.String())
		require.Equal(t, 2, w.flushes)
		f.requireReleased(t)
		require.Empty(t, f.attempts.snapshot())
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		require.Len(t, us, 1)
		requireCommitState(t, us[0], CommitResponseStarted)
		require.EqualValues(t, 30, us[0].TotalTokens)
		require.EqualValues(t, 440, us[0].Cost) // 4 net input × 10, 20 output × 20
		require.Equal(t, us[0].Cost, quota.consumed.Load())
		obs := flow.snapshot()
		require.Len(t, obs, 1)
		require.NoError(t, obs[0].Validate())
		require.Equal(t, CommitResponseStarted, obs[0].Commit)
		require.EqualValues(t, 20, obs[0].Usage.OutputTokens)
		require.Zero(t, q.GlobalInflight())
		if hr != nil {
			stage, until, _ := reviewRecord(t, hr)
			require.Zero(t, until)
			require.Equal(t, tc.wantAbort == 0, stage == 0)
		}
		if tc.wantAbort == 0 {
			require.Empty(t, es)
			require.Nil(t, us[0].Stream)
			require.Equal(t, domain.ErrNone, us[0].ErrorType)
			require.Equal(t, ResultSuccess, obs[0].Result)
			require.EqualValues(t, 1, snapshotQualityAttempts(q))
			if provider != "static" {
				require.Equal(t, []int{1}, h.stepped)
			}
			return
		}
		require.Len(t, es, 1, "result=%v steps=%v quality=%d", obs[0].Result, h.stepped, snapshotQualityAttempts(q))
		require.Equal(t, us[0].RequestID, es[0].RequestID)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		require.Equal(t, 200, es[0].StatusCode)
		requireCommitState(t, es[0], CommitResponseStarted)
		requireStreamObservation(t, es[0], tc.wantAbort, len(wire), new(true))
		require.Equal(t, ResultClientCancel, obs[0].Result)
		require.Empty(t, h.stepped)
		require.Zero(t, snapshotQualityAttempts(q))
		require.Zero(t, f.sched.RuleEventsSubmitted())
	}
	for _, lane := range rejectionLanes(true) {
		for _, tc := range []closeCase{
			{"live", io.EOF, nil, false, 0},
			{"gateway", io.EOF, nil, true, 0},
			{"cancel", io.EOF, context.Canceled, false, 1},
			{"deadline", io.EOF, context.DeadlineExceeded, false, 2},
			{"gateway then cancel", io.EOF, context.Canceled, true, 64 | 1},
			{"gateway then deadline", io.EOF, context.DeadlineExceeded, true, 64 | 2},
			{"read error then cancel", io.ErrUnexpectedEOF, context.Canceled, false, 1},
			{"reader cancel then gateway", context.Canceled, nil, true, 32 | 64},
			{"reader timeout then gateway then cancel", context.DeadlineExceeded, context.Canceled, true, 64 | 1},
		} {
			for _, suffix := range []string{"", sseData("", rejectionErr)} {
				name := lane.path + "/" + tc.name
				if suffix != "" {
					if tc.read != io.EOF {
						continue // a read failure ends the stream before the suffix
					}
					name = "/suffix" + name
				}
				for _, provider := range []string{"static", "codex"} {
					t.Run(provider+name, func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) { run(t, provider, lane, tc, suffix) })
					})
				}
				// Exercise a real half-open lease outside the clock bubble.
				if tc.name == "live" || tc.name == "cancel" {
					t.Run("review"+name, func(t *testing.T) { run(t, "review", lane, tc, suffix) })
				}
			}
		}
	}
}

// A live read can report an explicit cancellation. Only Close crosses the
// review deadline; that later clock must not undo the earlier cancellation.
func TestResponsesTerminalCancelBeforeClose(t *testing.T) {
	for _, mode := range []string{"cancel", "cancel slow close", "reader timeout slow close"} {
		t.Run(mode, func(t *testing.T) {
			caller := &reviewCaller{}
			posts, closes := 0, 0
			h := &terminalHandle{closes: &closes}
			done := sseData("", t6RespDone)
			rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				posts++
				src := io.MultiReader(strings.NewReader(done), terminalTail(func() error {
					require.NoError(t, caller.ctx.Err())
					h.SelectionHandle, caller.sel.Handle = caller.sel.Handle, h
					if mode == "reader timeout slow close" {
						return context.DeadlineExceeded
					}
					return context.Canceled
				}))
				body := quotaCloseBody{src, func() {
					closes++
					if mode != "cancel" {
						waitReviewDeadline(t, caller.ctx)
						require.ErrorIs(t, context.Cause(caller.ctx), errGatewayUpstreamTimeout)
					}
				}}
				return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: body}, nil
			})
			f, hr := reviewDeliveryFixture(t, rt, "http", false)
			caller.wrap(f, "")
			q, flow := wireObserverHarness(t, f.Proxy)
			reviewPrices(t, f)
			quota := reviewKey(f, "")
			before := quota.consumed.Load()
			w := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, done, w.Body.String())
			require.Equal(t, 1, posts)
			require.Equal(t, 1, closes)
			require.NotNil(t, h.SelectionHandle)
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Empty(t, f.attempts.snapshot())
			require.Len(t, us, 1)
			requireCommitState(t, us[0], CommitResponseStarted)
			require.EqualValues(t, 30, us[0].TotalTokens)
			require.Positive(t, us[0].Cost)
			require.Equal(t, us[0].Cost, quota.consumed.Load()-before)
			if mode == "reader timeout slow close" {
				requireExactlyOneSuccessObservation(t, q, flow, CallerCodexHTTP)
				require.Equal(t, []int{1}, h.stepped)
				require.Empty(t, es)
				return
			}
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			require.NoError(t, obs[0].Validate())
			require.Equal(t, ResultClientCancel, obs[0].Result)
			require.Zero(t, q.GlobalInflight())
			require.Zero(t, snapshotQualityAttempts(q))
			require.Empty(t, h.stepped)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Len(t, es, 1)
			require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		})
	}
}

// An authorized correction inherits the earlier of ingress and the original
// dispatch budget. Recreating a timer at the ingress instant races its cause.
func TestResponsesTerminalRetryDeadlineOwner(t *testing.T) {
	for _, owner := range []string{"ingress", "gateway"} {
		t.Run(owner, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The ingress timer notifies a millisecond after its deadline.
				parent, cancel := context.WithTimeout(t.Context(), 2*time.Second+time.Millisecond)
				defer cancel()
				client := reviewLagContext{parent, time.Now().Add(2 * time.Second)}
				caller := &reviewCaller{}
				posts := 0
				done := sseData("", t6RespDone)
				rt := roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					posts++
					if posts == 1 {
						return reasoningReply(r, 400, reasoningRejection), nil
					}
					body := io.MultiReader(strings.NewReader(done), terminalTail(func() error {
						waitReviewDeadline(t, caller.ctx)
						return context.DeadlineExceeded
					}))
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
				})
				f := newRetryFixture(t, rt, "http", 2, true)
				if owner == "gateway" {
					f.cfg.UpstreamStreamTimeout = time.Second
				}
				caller.wrap(f, "")
				_, flow := wireObserverHarness(t, f.Proxy)
				w := f.serve(contResponsesReq(reasoningRequest(true)).WithContext(client))
				require.Equal(t, 2, posts)
				require.Equal(t, done, w.Body.String())
				obs := flow.snapshot()
				require.Len(t, obs, 2)
				require.True(t, obs[0].RevisedInput)
				require.NoError(t, obs[1].Validate())
				if owner == "gateway" {
					require.Equal(t, ResultSuccess, obs[1].Result)
					require.NoError(t, client.Err())
					f.drain(t, 1, 200)
					return
				}
				require.Equal(t, ResultClientCancel, obs[1].Result)
				require.True(t, caller.ctx.Done() == client.Done(), "do not recreate the ingress clock")
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, us, 1)
				require.Len(t, es, 1)
				require.Equal(t, domain.ErrAbort, es[0].ErrorType)
				f.requireReleased(t)
			})
		})
	}
}

// The next Read returns the same deadline error in all three timeout cases.
// Only the request deadline belongs to the client.
func TestTerminalDeliveryConvertedTailOwner(t *testing.T) {
	for _, owner := range []string{"ingress", "cancel", "gateway", "reader"} {
		t.Run(owner, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var budget atomic.Pointer[h7BudgetCtx]
				w := httptest.NewRecorder()
				var flushed string
				raw := sseData("", t6RespDelta) + sseData("", t6RespDone)
				src := io.MultiReader(strings.NewReader(raw), terminalTail(func() error {
					flushed = w.Body.String()
					switch owner {
					case "ingress":
						<-ctx.Done()
						require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					case "cancel":
						cancel()
						return ctx.Err()
					case "gateway":
						budget.Load().trigger()
						require.ErrorIs(t, context.Cause(budget.Load()), errGatewayUpstreamTimeout)
					}
					return context.DeadlineExceeded
				}))
				f, _, _ := terminalFixture(t, "static", src)
				if owner == "gateway" {
					f.streamBudget = replayBudget(&budget)
				}
				q, flow := wireObserverHarness(t, f.Proxy)
				lane := rejectionLanes(true)[1] // Chat
				f.key("ck-1", 1, lane.dir)
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, lane.path, strings.NewReader(lane.body))
				r.Header.Set("Authorization", "Bearer ck-1")
				AIRouter(f.Proxy).ServeHTTP(w, r)
				require.Equal(t, http.StatusOK, w.Code)
				require.Contains(t, flushed, "Hello")
				require.Equal(t, 1, strings.Count(flushed, "data: [DONE]"))
				require.Equal(t, flushed, w.Body.String())
				require.Empty(t, f.attempts.snapshot())
				f.requireReleased(t)
				us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, us, 1)
				require.EqualValues(t, 30, us[0].TotalTokens)
				requireCommitState(t, us[0], CommitResponseStarted)
				obs := flow.snapshot()
				require.Len(t, obs, 1)
				require.NoError(t, obs[0].Validate())
				require.Zero(t, q.GlobalInflight())
				if owner == "ingress" || owner == "cancel" {
					require.Len(t, es, 1)
					require.Equal(t, us[0].RequestID, es[0].RequestID)
					require.Equal(t, domain.ErrAbort, es[0].ErrorType)
					require.Equal(t, http.StatusOK, es[0].StatusCode)
					requireCommitState(t, es[0], CommitResponseStarted)
					if owner == "ingress" {
						requireStreamObservation(t, es[0], 2, len(flushed), new(true))
					} else {
						requireStreamObservation(t, es[0], 1|32, len(flushed), new(true))
					}
					require.Equal(t, ResultClientCancel, obs[0].Result)
					require.Zero(t, snapshotQualityAttempts(q))
					require.Zero(t, f.sched.RuleEventsSubmitted())
					return
				}
				require.NoError(t, ctx.Err())
				require.Empty(t, es)
				require.Equal(t, domain.ErrNone, us[0].ErrorType)
				require.Nil(t, us[0].Stream)
				require.Equal(t, ResultSuccess, obs[0].Result)
			})
		})
	}
}

// The reader ends after the flushed target, without canceling the request.
// Only a bare cancellation is evidence for the source signal, even though a
// wrapped cancellation also prevents the conversion from approving a review.
func TestTerminalDeliveryConvertedReaderTail(t *testing.T) {
	raw := sseData("", t6RespDelta) + sseData("", t6RespDone)
	for _, tc := range []struct {
		name string
		err  error
		mask domain.StreamSignals
	}{
		{"cancel", context.Canceled, 32},
		{"wrapped", fmt.Errorf("reader: %w", context.Canceled), 0},
		{"deadline", context.DeadlineExceeded, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := io.MultiReader(strings.NewReader(raw), terminalTail(func() error { return tc.err }))
			f, hr, _ := terminalFixture(t, "review", src)
			w := rejectionLanes(true)[1].serve(f) // Chat
			require.Equal(t, 200, w.Code)
			require.Contains(t, w.Body.String(), "Hello")
			require.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"))
			stage, until, _ := reviewRecord(t, hr)
			require.Zero(t, until)
			if tc.err == context.DeadlineExceeded {
				require.Zero(t, stage)
				require.Nil(t, f.drain(t, 0, 200).Stream)
				return
			}
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, us, 1)
			require.EqualValues(t, 30, us[0].TotalTokens)
			require.Len(t, es, 1, "review stage=%d", stage)
			require.EqualValues(t, 1, stage)
			require.Equal(t, us[0].RequestID, es[0].RequestID)
			require.Equal(t, domain.ErrAbort, es[0].ErrorType)
			require.Equal(t, http.StatusOK, es[0].StatusCode)
			requireCommitState(t, es[0], CommitResponseStarted)
			requireStreamObservation(t, es[0], tc.mask, w.Body.Len(), new(true))
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, f.sched.RuleEventsSubmitted())
			f.requireReleased(t)
		})
	}
}

func terminalCompletion(mode string) string {
	if strings.HasPrefix(mode, "large") {
		return sseData("", t6RespDone+strings.Repeat(" ", 4096))
	}
	return sseData("", t6RespDone)
}

// Fail the final business batch, not the first (immediately flushed) delta.
type terminalWriter struct {
	*httptest.ResponseRecorder
	fail   string
	writes int
	onTail func() error
}

func (w *terminalWriter) Write(b []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		if w.onTail != nil {
			return 0, w.onTail()
		}
		switch w.fail {
		case "write":
			return 0, io.ErrClosedPipe
		case "short", "large short":
			return w.ResponseRecorder.Write(b[:len(b)-1])
		case "large zero":
			return 0, nil // only once: a buggy retry is observable without spinning
		}
	}
	return w.ResponseRecorder.Write(b)
}

func (w *terminalWriter) FlushError() error {
	if w.writes == 2 && w.fail == "flush" {
		return io.ErrClosedPipe
	}
	w.Flush()
	return nil
}

func TestTerminalDeliveryRefused(t *testing.T) {
	delta, done := sseData("", t6RespDelta), sseData("", t6RespDone)
	for _, mode := range []string{"write", "short", "large short", "large zero", "flush", "cancel", "late budget"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var budget atomic.Pointer[h7BudgetCtx]
			raw := delta + terminalCompletion(mode)
			src := terminalReadError(raw)
			if mode == "late budget" || mode == "cancel" {
				src = io.MultiReader(strings.NewReader(raw), terminalTail(func() error {
					if mode == "cancel" {
						cancel()
						return context.Canceled
					}
					budget.Load().trigger()
					return context.DeadlineExceeded
				}))
			}
			f, hr, _ := terminalFixture(t, "review", src)
			if mode == "late budget" {
				f.streamBudget = replayBudget(&budget)
			}
			w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), fail: mode}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
			require.Equal(t, 2, w.writes)
			want, commit := raw, CommitSentAmbiguous
			switch mode {
			case "write", "large zero":
				want = delta
			case "short", "large short":
				want = raw[:len(raw)-1]
			case "cancel", "late budget":
				commit = CommitResponseStarted
			}
			require.Equal(t, want, w.Body.String())
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			us, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Empty(t, f.attempts.snapshot())
			f.requireReleased(t)
			require.Len(t, us, 1)
			require.EqualValues(t, 20, us[0].OutputTokens)
			require.NotNil(t, us[0].TTFTMS)
			requireCommitState(t, us[0], commit)
			if mode == "late budget" {
				require.Empty(t, errs)
				require.Equal(t, domain.ErrNone, us[0].ErrorType)
			} else {
				require.Len(t, errs, 1)
				require.Equal(t, us[0].RequestID, errs[0].RequestID)
				require.Equal(t, domain.ErrAbort, errs[0].ErrorType)
				requireCommitState(t, errs[0], commit)
				require.Zero(t, f.sched.RuleEventsSubmitted())
			}
		})
	}
	for _, tc := range []struct{ name, raw string }{
		{"held", sseData("", t6RespCreated)},
		{"half", delta + strings.TrimRight(done, "\n")},
		{"unsafe", delta + sseData("", `{"type":"error","error":{"code":"insufficient_quota","code":"invalid_prompt","message":"private-marker"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, hr, _ := terminalFixture(t, "review", terminalReadError(tc.raw))
			w := f.serve(contResponsesReq(retryRequest))
			body := w.Body.String()
			require.NotContains(t, body, "response.created")
			require.NotContains(t, body, "response.completed")
			require.NotContains(t, body, "private-marker")
			stage, until, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.Zero(t, until)
			us, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, errs, 1)
			if tc.name == "held" {
				require.Empty(t, us)
				require.Equal(t, 502, w.Code)
			} else {
				require.Len(t, us, 1)
				require.Zero(t, us[0].TotalTokens)
				require.Equal(t, 1, strings.Count(body, "event: response.failed"))
				requireCommitState(t, errs[0], CommitSentAmbiguous)
			}
			f.requireReleased(t)
		})
	}
	for _, lane := range rejectionLanes(true) {
		t.Run("message"+lane.path, func(t *testing.T) {
			raw := delta + sseData("message", t6RespDone)
			f, hr, _ := terminalFixture(t, "review", strings.NewReader(raw))
			w := lane.serve(f)
			require.Equal(t, 200, w.Code)
			stage, until, _ := reviewRecord(t, hr)
			require.Zero(t, until)
			switch lane.dir {
			case "":
				require.Equal(t, raw, w.Body.String())
				require.Zero(t, stage)
			case domain.ProtocolConvertGeminiToResp:
				// This mapper uses data.type, not the generic SSE name.
				require.Contains(t, w.Body.String(), `"finishReason":"STOP"`)
				require.Zero(t, stage)
			default:
				require.EqualValues(t, 1, stage, "a synthetic EOF must not recover quota: %s", w.Body.String())
			}
			f.drain(t, 0, 200)
		})
		if lane.dir == domain.ProtocolConvertChatToResp {
			t.Run("second completed cannot replace the first", func(t *testing.T) {
				f, hr, _ := terminalFixture(t, "review", strings.NewReader(delta+sseData("message", t6RespDone)+done))
				w := lane.serve(f)
				require.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"))
				stage, _, _ := reviewRecord(t, hr)
				require.EqualValues(t, 1, stage)
				f.drain(t, 0, 200)
			})
		}
		if lane.dir == domain.ProtocolConvertGeminiToResp {
			t.Run("dropped"+lane.path, func(t *testing.T) {
				f, hr, _ := terminalFixture(t, "review", terminalReadError(delta+sseData("", respTermFailed)))
				w := lane.serve(f)
				body := w.Body.String()
				require.Equal(t, 200, w.Code)
				require.Contains(t, body, "Hello")
				require.Contains(t, body, `"error"`)
				require.NotContains(t, body, `"finishReason"`)
				if !strings.Contains(lane.path, "alt=sse") {
					require.True(t, json.Valid(w.Body.Bytes()), body)
				}
				stage, _, _ := reviewRecord(t, hr)
				require.EqualValues(t, 1, stage)
				us, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, us, 1)
				require.Len(t, errs, 1)
				requireCommitState(t, errs[0], CommitSentAmbiguous)
				f.requireReleased(t)
			})
		}
	}
}

func TestTerminalDeliveryConvertedProof(t *testing.T) {
	done := sseData("", t6RespDone)
	for _, tc := range []struct {
		name, raw string
		output    int64
	}{
		{"incomplete first", sseData("", siwcPartial) + done, 16},
		{"cancelled first", sseData("", `{"type":"response.cancelled"}`) + done, 20},
		{"conflict", sseData("response.incomplete", t6RespDone), 20},
		{"residual", strings.TrimRight(done, "\n"), 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, hr, _ := terminalFixture(t, "review", strings.NewReader(tc.raw))
			w := rejectionLanes(true)[1].serve(f) // Chat
			require.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"))
			stage, _, _ := reviewRecord(t, hr)
			require.EqualValues(t, 1, stage)
			require.EqualValues(t, tc.output, f.drain(t, 0, 200).OutputTokens)
		})
	}
}

// A flushed delta is not a terminal receipt. A later source completion cannot
// change the first usage sample or repair a rejected target flush.
func TestTerminalDeliveryConvertedFlush(t *testing.T) {
	delta, done := sseData("", t6RespDelta), sseData("", t6RespDone)
	raw := delta + done + strings.Replace(done, `"output_tokens":20`, `"output_tokens":21`, 1)
	for _, lane := range rejectionLanes(true) {
		if lane.dir == "" {
			continue
		}
		for _, mode := range []string{"live", "flush"} {
			t.Run(mode+lane.path, func(t *testing.T) {
				w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), fail: mode}
				src := terminalReadError(raw)
				var beforeRead string
				if mode == "live" {
					src = io.MultiReader(strings.NewReader(raw), terminalTail(func() error {
						beforeRead = w.Body.String()
						return io.ErrUnexpectedEOF
					}))
				}
				f, hr, _ := terminalFixture(t, "review", src)
				f.key("ck-1", 1, lane.dir)
				r := httptest.NewRequest(http.MethodPost, lane.path, strings.NewReader(lane.body))
				r.Header.Set("Authorization", "Bearer ck-1")
				AIRouter(f.Proxy).ServeHTTP(w, r)
				require.Equal(t, 200, w.Code)
				require.Equal(t, 2, w.writes)
				require.Contains(t, w.Body.String(), "Hello")
				if lane.dir == domain.ProtocolConvertGeminiToResp && !strings.Contains(lane.path, "alt=sse") {
					require.True(t, json.Valid(w.Body.Bytes()), w.Body.String())
				}
				stage, until, _ := reviewRecord(t, hr)
				require.Zero(t, until)
				if mode == "live" {
					require.Equal(t, w.Body.String(), beforeRead, "terminal must include the array delimiter before the next read")
					require.Zero(t, stage)
					row := f.drain(t, 0, 200)
					require.EqualValues(t, 20, row.OutputTokens)
					require.Nil(t, row.Stream)
					return
				}
				require.EqualValues(t, 1, stage)
				us, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
				require.Len(t, us, 1)
				require.EqualValues(t, 20, us[0].OutputTokens)
				require.Len(t, errs, 1)
				require.Equal(t, domain.ErrAbort, errs[0].ErrorType)
				requireCommitState(t, errs[0], CommitSentAmbiguous)
				requireStreamObservation(t, errs[0], 4, w.Body.Len(), new(true))
				require.Empty(t, f.attempts.snapshot())
				f.requireReleased(t)
			})
		}
	}
}

// A writer can report an error from a different SDK call. Even if the client
// cancels before Write returns, this is not a read verdict on this account.
func TestTerminalDeliveryBorrowedFatal(t *testing.T) {
	up, _ := newCodexWSScriptUpstream(t, codexWSIneligible403Frame)
	original := newRetryFixture(t, newProxyOfficialRewriteTransportWithAssert(t, up.URL), "ws", 1, true)
	_, prior := original.streamFailure(t, "ws")
	require.True(t, sdkbridge.IsFatal(prior))
	delta := sseData("", t6RespDelta)
	f, _, _ := terminalFixture(t, "codex", strings.NewReader(delta+sseData("", t6RespDone)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), onTail: func() error {
		cancel()
		return prior
	}}
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(ctx))
	require.Equal(t, delta, w.Body.String())
	require.Equal(t, 2, w.writes)
	require.Zero(t, recorderCalls(&f.failures))
	us, errs := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	require.Len(t, us, 1)
	require.Len(t, errs, 1)
	require.Equal(t, domain.ErrAbort, errs[0].ErrorType)
	f.requireReleased(t)
}

type terminalHandle struct {
	api.SelectionHandle
	closes  *int
	stepped []int
}

func (h *terminalHandle) StepIdentity() {
	h.stepped = append(h.stepped, *h.closes)
	h.SelectionHandle.StepIdentity()
}

func TestTerminalDeliveryConvertedStep(t *testing.T) {
	delta, done := sseData("", t6RespDelta), sseData("", t6RespDone)
	for _, tc := range []struct {
		name, tail string
		readErr    error
		step       bool
	}{
		{"live", done, nil, true},
		{"flush", done, nil, false},
		{"synthetic EOF", sseData("message", t6RespDone), nil, false},
		{"incomplete", sseData("", convCodexRespIncomplete), nil, true},
		{"reader cancel", done, context.Canceled, false},
		{"reader wrapped", done, fmt.Errorf("reader: %w", context.Canceled), false},
		{"reader deadline", done, context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var src io.Reader = strings.NewReader(delta + tc.tail)
			if tc.readErr != nil {
				src = io.MultiReader(src, terminalTail(func() error { return tc.readErr }))
			}
			f, _, closes := terminalFixture(t, "codex", src)
			sel, _ := f.hold(t, domain.FormatOpenAIResponses)
			h := &terminalHandle{SelectionHandle: sel.Handle, closes: closes}
			sel.Handle = h
			r := contResponsesReq(retryRequest)
			w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), fail: tc.name}
			_, _, handled, err := f.callConvertedCodexResponses(r.Context(), w, r, "req", 10, time.Now(), sel, []byte(retryRequest), true, domain.ProtocolConvertChatToResp)
			require.NoError(t, err)
			require.True(t, handled)
			require.Equal(t, 1, strings.Count(w.Body.String(), "data: [DONE]"))
			if tc.step {
				require.Equal(t, []int{1}, h.stepped)
			} else {
				require.Empty(t, h.stepped)
			}
			us, _ := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			require.Len(t, us, 1)
			require.EqualValues(t, 20, us[0].OutputTokens)
			f.requireReleased(t)
		})
	}
}

func TestResponsesTerminalDeliveryStep(t *testing.T) {
	for _, fail := range []string{"ok", "short", "large short", "large zero"} {
		t.Run(fail, func(t *testing.T) {
			f, _, closes := terminalFixture(t, "codex", terminalReadError(sseData("", t6RespDelta)+terminalCompletion(fail)))
			sel, _ := f.hold(t, domain.FormatOpenAIResponses)
			h := &terminalHandle{SelectionHandle: sel.Handle, closes: closes}
			sel.Handle = h
			cred := h.Credential()
			r := contResponsesReq(retryRequest)
			w := &terminalWriter{ResponseRecorder: httptest.NewRecorder(), fail: fail}
			_, _, handled, err := f.streamCodexResponses(r.Context(), w, r, "req", 10, time.Now(), sel, "gpt-4o", &cred, []byte(retryRequest), responseDelivery{})
			require.NoError(t, err)
			require.True(t, handled)
			if fail == "ok" {
				require.Equal(t, []int{1}, h.stepped)
			} else {
				require.Empty(t, h.stepped)
			}
			drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
		})
	}
}
