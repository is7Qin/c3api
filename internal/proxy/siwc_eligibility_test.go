// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// The business connection and the independent probe use distinct loopback
// servers. The test can release the POST before or after ServeHTTP.
type reviewPOST struct {
	entered chan struct{}
	release func()
	calls   atomic.Int32
	header  http.Header
	body    []byte
}

func reviewLoopback(t *testing.T, wsURL string, status int) (http.RoundTripper, *reviewPOST) {
	t.Helper()
	gate := make(chan struct{})
	p := &reviewPOST{entered: make(chan struct{}), release: sync.OnceFunc(func() { close(gate) })}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.calls.Add(1) != 1 || r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Error("unexpected eligibility request")
			w.WriteHeader(500)
			return
		}
		p.header, p.body = r.Header.Clone(), readFakeUpstreamBody(r)
		close(p.entered)
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(status)
		if status == 403 {
			_, _ = io.WriteString(w, codexWSIneligible403Frame)
		}
	}))
	t.Cleanup(up.Close)
	t.Cleanup(p.release)
	ws, post := newFirstFrameGuardTransport(t, wsURL), newFirstFrameGuardTransport(t, up.URL)
	return roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			return post.RoundTrip(r)
		}
		return ws.RoundTrip(r)
	}), p
}

func reviewStats(t *testing.T, w *sdkbridge.SIWCEligibilityWorker) map[string]int64 {
	t.Helper()
	b, err := json.Marshal(w.Stats())
	require.NoError(t, err)
	var stats map[string]int64
	require.NoError(t, json.Unmarshal(b, &stats))
	return stats
}

func (p *reviewPOST) wait(t *testing.T, w *sdkbridge.SIWCEligibilityWorker) {
	t.Helper()
	require.EqualValues(t, 1, reviewStats(t, w)["eligibility_admitted"])
	select {
	case <-p.entered:
	case <-time.After(4 * time.Second):
		t.Fatalf("missing independent POST: %v", w.Stats())
	}
	require.EqualValues(t, 1, reviewStats(t, w)["eligibility_inflight"])
	require.Equal(t, int32(1), p.calls.Load())
}

// Loopback 200 cases only need the fixture's two reads. All writes and
// concurrency fences are exercised against PostgreSQL in TestSIWCReviewPG.
type reviewFixtureReads struct {
	*repository.AccountRepo
	accounts []*domain.Account
}

func (s reviewFixtureReads) GetAccountWithTemplate(_ context.Context, id int64) (*domain.Account, error) {
	for _, a := range s.accounts {
		if a.ID == id {
			return a, nil
		}
	}
	return nil, repository.ErrNotFound
}

func attachReview(t *testing.T, f *retryFixture) *sdkbridge.SIWCEligibilityWorker {
	t.Helper()
	store := reviewFixtureReads{accounts: f.accounts}
	w := sdkbridge.NewSIWCEligibilityWorker(sdkbridge.FailureDeps{Store: store, Failer: f.sched, Latch: latch.NewLatchStore()},
		func(ctx context.Context, id int64) (*domain.AccountCredential, error) {
			a, err := store.GetAccountWithTemplate(ctx, id)
			if err != nil {
				return nil, err
			}
			c := domain.CredentialFromExt(a.Ext)
			c.IdentityRevision, c.FailureEpoch = a.IdentityRevision, a.FailureEpoch
			return &c, nil
		}, f.sched.SIWCReviewEgress)
	require.NoError(t, w.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, w.Close(context.Background())) })
	f.siwcEligibility = w
	return w
}

func requireNoReview(t *testing.T, w *sdkbridge.SIWCEligibilityWorker) {
	t.Helper()
	stats := reviewStats(t, w)
	require.Zero(t, stats["eligibility_admitted"])
	require.Zero(t, stats["eligibility_suppressed"])
}

// Synchronous ServeHTTP only: Enqueue runs after health submission and
// observation, but the dispatch still owns its lease until the sink returns.
func checkReviewOrder(t *testing.T, p *Proxy, attempts *captureAttemptSink) {
	p.SetAttemptLogs(retryInterrupt{attempts, func() {
		require.EqualValues(t, 1, p.sched.RuleEventsSubmitted())
		requireNoReview(t, p.siwcEligibility)
	}})
}

func TestSIWCReviewHandoff(t *testing.T) {
	t.Run("cancel_during_recording", func(t *testing.T) {
		up, ws := newCodexWSCloseUpstream(t, websocket.StatusInternalError, protocolMetadataFrame)
		rt, post := reviewLoopback(t, up.URL, 200)
		post.release()
		f := newReplayFixture(t, rt)
		f.useSIWC(t)
		worker := attachReview(t, f)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.SetAttemptLogs(retryInterrupt{&f.attempts, cancel})
		out := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Equal(t, 502, out.Code)
		require.Equal(t, domain.Err5xx, f.replayFailure(t, ws, 0, CommitNotSent).ErrorType)
		require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
		requireNoReview(t, worker)
	})

	t.Run("no_punishment_or_recorders", func(t *testing.T) {
		up, ws := newCodexWSCloseUpstream(t, websocket.StatusInternalError, protocolMetadataFrame)
		rt, post := reviewLoopback(t, up.URL, 200)
		f := newRetryFixture(t, rt, domain.CodexResponsesTransportWS, 2, false)
		f.useSIWC(t)
		f.SetAttemptLogs(nil)
		worker := attachReview(t, f)
		require.Equal(t, 502, f.serve(contResponsesReq(retryRequest)).Code)
		require.Len(t, ws.framesSnapshot(), 1)
		require.Equal(t, domain.Err5xx, f.drain(t, 0, 0).ErrorType)
		require.Zero(t, f.sched.RuleEventsSubmitted())
		post.wait(t, worker)
		post.release()
	})
}

// Return the actual replay-veto error from a previous stream as a network
// failure on this socket. It stays visible to attribution, never to review.
type borrowedCloseConn struct {
	io.ReadWriteCloser
	prior error
}

func (c borrowedCloseConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if err != nil {
		err = c.prior
	}
	return n, err
}

func TestSIWCReviewExcluded(t *testing.T) {
	overflow := make([]string, 65)
	for i := range overflow {
		overflow[i] = protocolMetadataFrame
	}
	partial := strings.TrimSuffix(codexWSQuotaNoStatusFrame, "}")
	require.Equal(t, sdkbridge.QuotaRejection{Unsafe: true}, sdkbridge.InspectResponsesFailure([]byte(partial)))
	for _, tc := range []struct {
		name   string
		frames []string
		status int
	}{
		{"content", []string{retryDelta}, 200}, {"overflow", overflow, 200},
		{"terminal", []string{responsesWSCompletedFrame}, 200}, {"other_code", []string{protocolMetadataFrame}, 502},
		{"aggregate", nil, 502}, {"converted", nil, 502}, {"native_ws", nil, 0}, {"oauth", nil, 502},
		{"quota", []string{codexWSQuotaNoStatusFrame}, 429}, {"unsafe", []string{partial}, 502},
		{"fatal", []string{codexWSIneligible403Frame}, 502},
		{"input_rejection", []string{`{"type":"error","status":400,` + reasoningRejection[1:]}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := websocket.StatusInternalError
			if tc.name == "other_code" {
				code = websocket.StatusGoingAway
			}
			up, ws := newCodexWSCloseUpstream(t, code, tc.frames...)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), domain.CodexResponsesTransportWS, 1, true)
			f.cfg.FailoverAttempts = 1
			if tc.name != "oauth" {
				f.useSIWC(t)
			}
			worker := attachReview(t, f)
			switch tc.name {
			case "aggregate":
				require.Equal(t, tc.status, f.serve(contResponsesReq(replayAggregate)).Code)
			case "native_ws":
				f.nativeFailure(t, wsRoundCreate)
			case "converted":
				f.key("ck-1", 1, domain.ProtocolConvertChatToResp)
				out := postChatConv(t, f.Proxy, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil)
				require.Equal(t, tc.status, out.Code)
			default:
				out := f.serve(contResponsesReq(retryRequest))
				require.Equal(t, tc.status, out.Code)
				if tc.name == "overflow" {
					require.Equal(t, 65, countType(sseTopLevelTypes(out.Body.String()), "codex.response.metadata"))
				}
			}
			require.Len(t, ws.framesSnapshot(), 1)
			requireNoReview(t, worker)
			if tc.name == "fatal" {
				require.Equal(t, 1, recorderCalls(&f.failures))
			} else {
				require.Zero(t, recorderCalls(&f.failures))
			}
		})
	}

	t.Run("half_open", func(t *testing.T) {
		up, ws := newCodexWSCloseUpstream(t, websocket.StatusInternalError, protocolMetadataFrame)
		mr := miniredis.RunT(t)
		f, hr, _ := quotaReplica(t, halfOpenHealth(t, mr), newFirstFrameGuardTransport(t, up.URL), "ws", siwcGuardExt(10, "at", "rt"), nil)
		suspendForReview(t, mr, f)
		worker := attachReview(t, f)
		require.Equal(t, 502, f.serve(contResponsesReq(retryRequest)).Code)
		f.replayFailure(t, ws, 0, CommitNotSent)
		stage, _, _ := reviewRecord(t, hr)
		require.EqualValues(t, 1, stage)
		requireNoReview(t, worker)
	})

	for _, phase := range []string{"cancel", "budget", "write_failure"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var budget atomic.Pointer[h7BudgetCtx]
			out := &gateWriter{header: make(http.Header), first: make(chan struct{}), release: make(chan struct{})}
			close(out.release)
			if phase == "write_failure" {
				var fail context.CancelFunc
				out.ctx, fail = context.WithCancel(t.Context())
				fail()
			}
			ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
				select {
				case <-out.first:
				case <-time.After(5 * time.Second):
					t.Error("missing heartbeat")
					return
				}
				switch phase {
				case "cancel":
					cancel()
				case "budget":
					budget.Load().trigger()
				}
				_ = c.Close(websocket.StatusInternalError, "")
			}}
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, newCodexWSServer(t, ws).URL), "ws", 1, true)
			f.useSIWC(t)
			worker := attachReview(t, f)
			if phase == "budget" {
				f.streamBudget = replayBudget(&budget)
			}
			f.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
			AIRouter(f.Proxy).ServeHTTP(out, contResponsesReq(retryRequest).WithContext(ctx))
			require.Len(t, ws.framesSnapshot(), 1)
			require.Empty(t, sseTopLevelTypes(out.body.String()))
			requireNoReview(t, worker)
		})
	}

	t.Run("backpressure", func(t *testing.T) {
		up, ws := newCodexWSScriptUpstream(t, t6RespCreated, strings.Repeat(" ", 8<<20)+retryDelta)
		synctest.Test(t, func(t *testing.T) {
			f := newRetryFixture(t, gateReplayWrite(pressureUpgrade(up.Config.Handler), false, nil), "ws", 1, true)
			f.useSIWC(t)
			worker := attachReview(t, f)
			out := f.serve(contResponsesReq(retryRequest))
			require.Equal(t, 502, out.Code, "prewarm=%d, delivered=%d", len(ws.prewarmsSnapshot()), out.Body.Len())
			row := f.replayFailure(t, ws, 0, CommitNotSent)
			require.Contains(t, *row.ErrorMessage, "bytes_timeout")
			requireNoReview(t, worker)
		})
	})

	// Borrow the SDK's actual marked close, not a fabricated error string.
	up, _ := newCodexWSCloseUpstream(t, websocket.StatusInternalError)
	first := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 1, true)
	first.useSIWC(t)
	_, prior := first.streamFailure(t, domain.CodexResponsesTransportWS)
	require.True(t, sdkbridge.ResponsesRetryAdvice(prior).Forbidden)
	require.Contains(t, first.truncationOf(prior, false).Error(), "ws close 1011")
	for _, tc := range []struct {
		name                     string
		upgrades, creates, posts int
	}{
		{"http", 0, 0, 1}, {"fallback_426", 1, 0, 1},
		{"fallback_1009", 1, 1, 1}, {"borrowed_ws", 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := tc.name
			leg := domain.CodexResponsesTransportWS
			ws := &codexWSUpstream{last: 200, frameScript: []string{}, closeCode: websocket.StatusMessageTooBig}
			switch phase {
			case "http":
				leg = domain.CodexResponsesTransportHTTP
			case "fallback_426":
				ws.last = 426
			case "borrowed_ws":
				ws.onCreate = func(*websocket.Conn) {} // close socket without a close frame
			}
			local := newFirstFrameGuardTransport(t, newCodexWSServer(t, ws).URL)
			var posts atomic.Int32
			f := newRetryFixture(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					_ = r.Body.Close()
					body := io.MultiReader(strings.NewReader(sseData("", protocolMetadataFrame)), iotest.ErrReader(prior))
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}, nil
				}
				resp, err := local.RoundTrip(r)
				if err == nil && phase == "borrowed_ws" {
					resp.Body = borrowedCloseConn{resp.Body.(io.ReadWriteCloser), prior}
				}
				return resp, err
			}), leg, 1, true)
			// SIWC uses the lazy 1009 fallback; 426 falls back on the backend profile.
			if phase != "fallback_426" {
				f.useSIWC(t)
			}
			worker := attachReview(t, f)
			require.Equal(t, 502, f.serve(contResponsesReq(retryRequest)).Code)
			requireNoReview(t, worker)
			require.EqualValues(t, tc.posts, posts.Load())
			require.Equal(t, tc.upgrades, ws.upgradesN())
			require.Len(t, ws.framesSnapshot(), tc.creates)
			row := f.drain(t, 1, 0)
			require.Contains(t, *row.ErrorMessage, "ws close 1011")
		})
	}
}

func TestSIWCReviewStream(t *testing.T) {
	const prompt = `{"model":"gpt-4o","input":"client-private-marker","tools":[{"type":"function","name":"private_tool"}],"stream":true}`
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{"immediate", []string{}},
		{"metadata", []string{protocolMetadataFrame}},
		{"held", []string{protocolMetadataFrame, t6RespCreated, `{"type":"response.in_progress","response":{"id":"resp_t6"}}`}},
		{"heartbeat", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var baseline string
			for _, enabled := range []bool{false, true} {
				out := &gateWriter{header: make(http.Header), first: make(chan struct{}), release: make(chan struct{})}
				close(out.release)
				ws := &codexWSUpstream{last: 200, frameScript: tc.frames, closeCode: websocket.StatusInternalError}
				if tc.name == "heartbeat" {
					ws.onCreate = func(c *websocket.Conn) {
						select {
						case <-out.first:
							_ = c.Close(websocket.StatusInternalError, "")
						case <-time.After(5 * time.Second):
							t.Error("missing heartbeat")
						}
					}
				}
				rt, post := reviewLoopback(t, newCodexWSServer(t, ws).URL, 200)
				f := newReplayFixture(t, rt)
				f.useSIWC(t)
				if enabled {
					attachReview(t, f)
					checkReviewOrder(t, f.Proxy, &f.attempts)
				}
				if tc.name == "heartbeat" {
					f.cfg.StreamKeepaliveInterval = 10 * time.Millisecond
				}
				req := contResponsesReq(prompt)
				req.Header.Set("Session-Id", "client-private-session")
				AIRouter(f.Proxy).ServeHTTP(out, req)
				commit := CommitNotSent
				body := out.body.String()
				if tc.name == "heartbeat" {
					commit = CommitUpstreamResponded
					require.Equal(t, 200, out.status)
					require.Contains(t, body, ": keepalive")
					require.Equal(t, 1, strings.Count(body, "event: error"))
					require.Equal(t, 1, strings.Count(body, "event: response.failed"))
					body = body[strings.Index(body, "event: error"):]
				} else {
					require.Equal(t, 502, out.status)
				}
				row := f.replayFailure(t, ws, 0, commit)
				require.Equal(t, domain.Err5xx, row.ErrorType)
				require.Equal(t, new("上游在终态前结束（ws close 1011；未交付内容）"), row.ErrorMessage)
				require.Equal(t, row.ErrorMessage, f.attempts.snapshot()[0].ErrorMessage)
				require.Zero(t, recorderCalls(&f.failures))
				f.sched.FlushRules()
				events := f.health.eventsFor(row.AccountID)
				require.Len(t, events, 1)
				require.Equal(t, rule.Kind5xx, events[0].kind)
				require.Equal(t, *row.ErrorMessage, events[0].message)
				if !enabled {
					baseline = body
					require.Zero(t, post.calls.Load())
					continue
				}
				require.Equal(t, baseline, body)
				post.wait(t, f.siwcEligibility)
				require.Contains(t, ws.framesSnapshot()[0], "client-private-marker")
				require.Contains(t, ws.framesSnapshot()[0], "private_tool")
				require.JSONEq(t, `{"model":"gpt-4o","input":[{"role":"user","content":[{"type":"input_text","text":"Reply only OK."}]}],"stream":true,"store":false,"max_output_tokens":64}`, string(post.body))
				require.NotEmpty(t, post.header.Get("session_id"))
				require.NotEmpty(t, ws.header(0).Get("session_id"))
				require.NotEqual(t, ws.header(0).Get("session_id"), post.header.Get("session_id"))
				require.Empty(t, post.header.Get("Session-Id"))
				post.release()
				eventually(t, "review finished", func() bool { return reviewStats(t, f.siwcEligibility)["eligibility_inflight"] == 0 })
				require.EqualValues(t, 1, reviewStats(t, f.siwcEligibility)["eligibility_unconfirmed"])
				require.Equal(t, int32(1), post.calls.Load())
			}
		})
	}
}
