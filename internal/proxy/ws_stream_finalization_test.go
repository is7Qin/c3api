// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// Signal only after net/http actually installed an immediate deadline.
type finalWire struct {
	http.ResponseWriter
	expired chan struct{}
}

func (w finalWire) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w finalWire) SetWriteDeadline(at time.Time) error {
	err := http.NewResponseController(w.ResponseWriter).SetWriteDeadline(at)
	if err == nil && !at.IsZero() && !at.After(time.Now()) {
		select {
		case w.expired <- struct{}{}:
		default:
		}
	}
	return err
}

func finalH1(t *testing.T, p *Proxy, expired chan struct{}) (*http.Response, <-chan struct{}, error) {
	t.Helper()
	return finalH1Post(t, p, expired, "/v1/responses", retryRequest)
}

// Return at headers so the peer can synchronize with a real client read.
func finalH1Post(t *testing.T, p *Proxy, expired chan struct{}, path, body string) (*http.Response, <-chan struct{}, error) {
	t.Helper()
	done := make(chan struct{})
	h := AIRouter(p)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(finalWire{w, expired}, r)
	}))
	t.Cleanup(peer.Close)
	client := peer.Client()
	client.Timeout = 6 * time.Second
	req, err := http.NewRequest(http.MethodPost, peer.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header = contResponsesReq(body).Header
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	return resp, done, err
}

func TestWSFinalErrorFooter(t *testing.T) {
	for _, mode := range []string{"fast", "late", "success_late"} {
		t.Run(mode, func(t *testing.T) {
			terminal := wsRoundLimit
			if mode == "success_late" {
				terminal = responsesWSCompletedFrame
			}
			up, ws := newCodexWSScriptUpstream(t, retryDelta, terminal)
			f := newRetryFixture(t, newFirstFrameGuardTransport(t, up.URL), "ws", 1, true)
			q, flow := wireObserverHarness(t, f.Proxy)
			var budget atomic.Pointer[h7BudgetCtx]
			f.streamBudget = replayBudget(&budget)
			expired := make(chan struct{}, 1)
			var live, crossed bool
			f.pipelineFlowAppend = func(o AttemptOutcome) {
				flow.append(o)
				b := budget.Load()
				live = b != nil && b.Err() == nil
				if mode != "fast" && live {
					b.trigger() // during accounting, after the last protocol flush
					crossed = b.Err() == context.DeadlineExceeded
				}
			}
			resp, done, err := finalH1(t, f.Proxy, expired)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, "HTTP/1.1", resp.Proto)
			require.Equal(t, 200, resp.StatusCode)
			require.Equal(t, []string{"chunked"}, resp.TransferEncoding)
			data, readErr := io.ReadAll(resp.Body)
			waitAdmissionWSDone(t, done)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.True(t, live)
			require.Equal(t, mode != "fast", crossed)
			require.Equal(t, 1, ws.upgradesN())
			require.Len(t, ws.prewarmsSnapshot(), 1)
			require.Len(t, ws.framesSnapshot(), 1)
			require.Empty(t, f.attempts.snapshot())
			require.EqualValues(t, 1, snapshotQualityAttempts(q))
			require.Zero(t, q.GlobalInflight())
			require.Zero(t, f.observationRejected.Load())
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			require.Len(t, us, 1)
			body := string(data)
			types := sseTopLevelTypes(body)
			require.Contains(t, body, "hello")
			require.True(t, strings.HasSuffix(body, "\n\n"))
			if mode == "success_late" {
				require.Empty(t, es)
				require.EqualValues(t, 11, us[0].TotalTokens)
				require.Equal(t, ResultSuccess, obs[0].Result)
				require.Zero(t, f.sched.RuleEventsSubmitted()) // no OK rule
				require.Equal(t, []string{"response.output_text.delta", "response.completed", ""}, types)
				require.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
			} else {
				require.Len(t, es, 1)
				require.Zero(t, us[0].TotalTokens)
				require.Equal(t, us[0].RequestID, es[0].RequestID)
				requireCommitState(t, es[0], CommitSentAmbiguous)
				require.Equal(t, 429, es[0].StatusCode)
				require.Equal(t, ResultFailed, obs[0].Result)
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
				// A generic error has an SSE event name but no top-level JSON type.
				require.Equal(t, []string{"response.output_text.delta", "", "response.failed"}, types)
				require.Equal(t, 1, strings.Count(body, "event: error\n"))
				require.Equal(t, 1, strings.Count(body, "event: response.failed\n"))
				require.NotContains(t, body, "[DONE]")
			}
			armed := len(expired) != 0 // the handler has joined its watcher
			t.Logf("WS → H1: crossed=%t events=%q bytes=%d usage=1 errors=%d expired=%t readErr=%v", crossed, types, len(data), len(es), armed, readErr)
			require.NoError(t, readErr, "complete H1 footer after all SSE frames")
			require.False(t, armed)
		})
	}
}

func finalRefusal(t *testing.T, frame, prefix string, read <-chan struct{}) (http.RoundTripper, *codexWSUpstream) {
	t.Helper()
	if prefix == "delta" {
		return finalRefusalAfter(t, frame, read, retryDelta)
	}
	if prefix == "empty" {
		read = nil
	}
	return finalRefusalAfter(t, frame, read)
}

// Delay the refusal until the client has actually read the promised prefix.
func finalRefusalAfter(t *testing.T, frame string, read <-chan struct{}, prefix ...string) (http.RoundTripper, *codexWSUpstream) {
	t.Helper()
	first := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		for _, event := range prefix {
			if err := c.Write(ctx, websocket.MessageText, []byte(event)); err != nil {
				t.Error(err)
				return
			}
		}
		if read != nil {
			select {
			case <-read:
			case <-ctx.Done():
				t.Error("prefix not delivered")
				return
			}
		}
		if err := c.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Error(err)
		}
	}}
	return newFirstFrameGuardTransport(t, newCodexWSServer(t, first).URL), first
}

// Inject at the real synchronous account action, never at dispatch or logging.
func finalActionFixture(t *testing.T, rt http.RoundTripper, n int, quota bool, act func()) (*retryFixture, func()) {
	t.Helper()
	if quota {
		calls := 0
		var extra []*domain.Account
		if n == 2 {
			tpl, other := preDeliveryCodexAccount(11)
			tpl.CodexResponsesTransport = "ws"
			extra = []*domain.Account{other}
		}
		f, hr, _ := quotaReplica(t, newHealthReadback(t), rt, "ws", codexPATExt(10, "fixture"), extra)
		if n == 2 {
			pinWSRoute(f.Proxy, 10, 11)
		}
		hr.client.AddHook(&filesAfterEval{after: func() error {
			calls++
			act()
			return nil
		}})
		return f, func() {
			require.Equal(t, 1, calls)
			act = func() {} // readback performs its own eval
			hr.requireQuota(t, 10, 7)
		}
	}
	f := newRetryFixture(t, rt, "ws", n, true)
	return f, finalFatalAction(t, f, rt, act)
}

func finalFatalAction(t *testing.T, f *retryFixture, rt http.RoundTripper, act func()) func() {
	t.Helper()
	calls := 0
	next := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{Store: &f.failures, Failer: f.sched})
	f.codex = sdkbridge.NewCodex(func(e sdkbridge.CredentialFailure) {
		calls++
		act()
		next(e)
	}, testEgressPool(rt), f.codexTable, sdkbridge.RotationDeps{})
	return func() {
		require.Equal(t, 1, calls)
		require.Equal(t, 1, recorderCalls(&f.failures))
		ri, ok := f.sched.Runtime(f.accounts[0].ID)
		require.True(t, ok)
		require.Equal(t, domain.StatusDisabled, ri.Status)
	}
}

func TestWSFinalMessagesRefusalH1(t *testing.T) {
	const request = `{"model":"gpt-4o","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":true}`
	for _, tc := range []struct {
		name, frame, block string
		status             int
		et                 domain.ErrorType
	}{
		{"ordinary", wsRoundLimit, "open", 429, domain.Err429},
		{"fatal", codexWSIneligibleFrame, "open", 0, domain.ErrNetwork},
		{"fatal403", codexWSIneligible403Frame, "open", 403, domain.Err4xx},
		{"no_block", wsRoundLimit, "none", 429, domain.Err429},
		{"already_closed", wsRoundLimit, "closed", 429, domain.Err429},
		{"expired", codexWSIneligibleFrame, "expire", 0, domain.ErrNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := []string{t6RespCreated}
			want := []string{"message_start"}
			if tc.block != "none" {
				prior = append(prior, t6RespDelta)
				want = append(want, "content_block_start", "content_block_delta")
			}
			if tc.block == "closed" {
				prior = append(prior, `{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"text":"Hello"}`)
				want = append(want, "content_block_stop")
			}
			read := make(chan struct{})
			rt, ws := finalRefusalAfter(t, tc.frame, read, prior...)
			expired := make(chan struct{}, 1)
			var budget atomic.Pointer[h7BudgetCtx]
			var crossed bool
			f, checkFatal := finalActionFixture(t, rt, 2, false, func() {
				if tc.block != "expire" {
					return
				}
				b := budget.Load()
				if b.Err() == nil {
					b.trigger() // synchronous credential action, before any error write
					crossed = b.Err() == context.DeadlineExceeded && context.Cause(b) == errGatewayUpstreamTimeout
				}
			})
			f.key("ck-1", 1, domain.ProtocolConvertMessToResp)
			f.streamBudget = replayBudget(&budget)
			q, flow := wireObserverHarness(t, f.Proxy)
			resp, done, err := finalH1Post(t, f.Proxy, expired, "/v1/messages", request)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, "HTTP/1.1", resp.Proto)
			require.Equal(t, 200, resp.StatusCode)
			require.Equal(t, []string{"chunked"}, resp.TransferEncoding)
			r := bufio.NewReader(resp.Body)
			prefix := strings.Join(readSSEFrames(t, r, len(want)), "\n") + "\n"
			require.Equal(t, want, sseTopLevelTypes(prefix))
			if tc.block != "none" {
				delta := frameOfType(t, sseFrames(t, prefix), "content_block_delta")
				require.Equal(t, "Hello", delta.Get("delta.text").Str)
				require.Equal(t, "0", delta.Get("index").Raw)
			}
			close(read)
			tail, readErr := io.ReadAll(r)
			waitAdmissionWSDone(t, done)
			us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
			f.requireReleased(t)
			require.Equal(t, 1, ws.upgradesN())
			require.Len(t, ws.prewarmsSnapshot(), 1)
			creates := ws.framesSnapshot()
			require.Len(t, creates, 1)
			require.Equal(t, "response.create", gjsonString([]byte(creates[0]), "type"))
			require.Empty(t, f.attempts.snapshot())
			require.Zero(t, q.GlobalInflight())
			require.Zero(t, f.observationRejected.Load())
			require.EqualValues(t, 1, snapshotQualityAttempts(q))
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			require.Equal(t, ResultFailed, obs[0].Result)
			require.Len(t, us, 1)
			require.Len(t, es, 1)
			require.NotEmpty(t, us[0].RequestID)
			require.Equal(t, us[0].RequestID, es[0].RequestID)
			for _, row := range []*domain.UsageLog{us[0], es[0]} {
				requireCommitState(t, row, CommitSentAmbiguous)
				require.Equal(t, domain.FormatAnthropic, row.Format)
				require.Equal(t, tc.status, row.StatusCode)
				require.Equal(t, tc.et, row.ErrorType)
				require.NotNil(t, row.TTFTMS)
				require.Zero(t, row.TotalTokens)
				require.Zero(t, row.CallCount)
				require.Zero(t, row.Cost)
			}
			msg := "upstream rejected request"
			if tc.frame == wsRoundLimit {
				msg = "slow down"
				require.Zero(t, recorderCalls(&f.failures))
				require.EqualValues(t, 1, f.sched.RuleEventsSubmitted())
			} else {
				checkFatal()
				require.Zero(t, f.sched.RuleEventsSubmitted())
			}
			t.Logf("H1 prefix=%q tail=%q readErr=%v deadline=%t create=1 status=%d commit=%s usage=1 errors=1 fatal=%d rules=%d", want, tail, readErr, crossed, tc.status, *es[0].CommitState, recorderCalls(&f.failures), f.sched.RuleEventsSubmitted())
			require.Equal(t, tc.block == "expire", crossed)
			require.NoError(t, readErr, "complete H1 footer")
			require.Empty(t, expired, "no write in flight during the account action")
			if crossed {
				require.Empty(t, tail)
				return
			}
			if tc.block == "open" {
				want = append(want, "content_block_stop")
			}
			want = append(want, "error")
			wire := prefix + string(tail)
			require.Equal(t, want, sseTopLevelTypes(wire))
			frames := sseFrames(t, wire)
			require.Len(t, frames, len(want))
			blocks := strings.Split(wire, "\n\n")
			require.Len(t, blocks, len(want)+1)
			require.Empty(t, blocks[len(want)])
			for i, event := range want {
				require.Equal(t, "event: "+event+"\ndata: "+frames[i].Raw, blocks[i])
				if strings.HasPrefix(event, "content_block_") {
					require.Equal(t, "0", frames[i].Get("index").Raw)
				}
			}
			require.JSONEq(t, `{"type":"error","error":{"type":"api_error","message":"`+msg+`"}}`, frames[len(frames)-1].Raw)
			require.NotContains(t, wire, "message_stop")
			require.NotContains(t, wire, "[DONE]")
		})
	}
}

func TestWSFinalCallbackH1(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{
		{"fatal", codexWSIneligibleFrame}, {"403", codexWSIneligible403Frame}, {"quota", wsErrFrame429},
	} {
		for _, prefix := range []string{"empty", "heartbeat", "delta"} {
			for _, mode := range []string{"live", "expire"} {
				t.Run(tc.name+"/"+prefix+"/"+mode, func(t *testing.T) {
					runFinalCallbackH1(t, tc.frame, prefix, mode, 1)
				})
			}
		}
	}
}

func TestWSFinalSuccessorH1(t *testing.T) {
	for _, prefix := range []string{"empty", "heartbeat"} {
		for _, mode := range []string{"live", "expire"} {
			t.Run(prefix+"/"+mode, func(t *testing.T) {
				runFinalCallbackH1(t, codexWSIneligibleFrame, prefix, mode, 2)
			})
		}
	}
}

func runFinalCallbackH1(t *testing.T, frame, prefix, mode string, n int) {
	t.Helper()
	read := make(chan struct{})
	rt, first := finalRefusal(t, frame, prefix, read)
	var second *codexWSUpstream
	if n == 2 {
		up, ws := newCodexWSScriptUpstream(t, responsesWSCompletedFrame)
		second = ws
		one, two := rt, newFirstFrameGuardTransport(t, up.URL)
		rt = roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				t.Error("unexpected non-WS dispatch")
				return nil, io.ErrUnexpectedEOF
			}
			var auth []string
			for k, v := range r.Header { // SDK keys may not be canonical
				if strings.EqualFold(k, "Authorization") {
					auth = append(auth, v...)
				}
			}
			switch strings.Join(auth, ",") {
			case "Bearer test-1":
				return one.RoundTrip(r)
			case "Bearer test-2":
				return two.RoundTrip(r)
			}
			t.Error("unexpected fixture identity")
			return nil, io.ErrUnexpectedEOF
		})
	}
	var budget atomic.Pointer[h7BudgetCtx]
	expired := make(chan struct{}, 1)
	var live, crossed bool
	quota := frame == wsErrFrame429
	owed := prefix == "delta" || prefix == "heartbeat" && frame != codexWSIneligibleFrame
	f, check := finalActionFixture(t, rt, n, quota, func() {
		b := budget.Load()
		live = b.Err() == nil
		if mode == "expire" && live {
			b.trigger()
			crossed = b.Err() == context.DeadlineExceeded && context.Cause(b) == errGatewayUpstreamTimeout
		}
	})
	q, flow := wireObserverHarness(t, f.Proxy)
	f.streamBudget = replayBudget(&budget)
	if prefix == "heartbeat" {
		f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
	}
	resp, done, readErr := finalH1(t, f.Proxy, expired)
	var body strings.Builder
	status := 0
	if readErr == nil {
		defer resp.Body.Close()
		status = resp.StatusCode
		r := bufio.NewReader(resp.Body)
		if prefix != "empty" {
			want := ": keepalive\n"
			if prefix == "delta" {
				want = retryDelta
			}
			for !strings.Contains(body.String(), want) {
				line, err := r.ReadString('\n')
				require.NoError(t, err, "client never saw %s", prefix)
				body.WriteString(line)
			}
			close(read)
		}
		_, readErr = io.Copy(&body, r)
	}
	waitAdmissionWSDone(t, done)
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	check()
	attempts, obs := f.attempts.snapshot(), flow.snapshot()
	wire := body.String()
	errorEvents, failedEvents := strings.Count(wire, "event: error\n"), strings.Count(wire, "event: response.failed\n")
	doneEvents := strings.Count(wire, "data: [DONE]")
	armed := len(expired) != 0 // the handler has joined its watcher
	creates := 0
	if second != nil {
		creates = len(second.framesSnapshot())
	}
	t.Logf("upgrades=%d prewarms=%d creates=%d+%d action=1 live=%t crossed=%t deadline=%t H1=%d bytes=%d types=%q readErr=%v attempts=%d errors=%d usage=%d flow=%d", first.upgradesN(), len(first.prewarmsSnapshot()), len(first.framesSnapshot()), creates, live, crossed, armed, status, len(wire), sseTopLevelTypes(wire), readErr, len(attempts), len(es), len(us), len(obs))
	require.NotErrorIs(t, readErr, context.DeadlineExceeded, "client watchdog fired")
	require.Equal(t, 1, first.upgradesN())
	require.Len(t, first.prewarmsSnapshot(), 1)
	require.Len(t, first.framesSnapshot(), 1)
	require.Equal(t, !quota || prefix != "empty", live) // uncommitted quota belongs to pipeline after caller cancel
	require.Equal(t, live && mode == "expire", crossed)
	require.Zero(t, f.sched.RuleEventsSubmitted())
	require.Zero(t, q.GlobalInflight())
	require.Zero(t, f.observationRejected.Load())
	require.NotContains(t, wire, "subscription_sharing_user_not_eligible")
	require.NotContains(t, wire, "You've reached your usage limit")
	require.NoError(t, readErr, "idle budget expiry must leave the H1 footer writable")
	require.False(t, armed)
	require.NotNil(t, resp)
	require.Equal(t, "HTTP/1.1", resp.Proto)
	if prefix != "empty" {
		require.Equal(t, []string{"chunked"}, resp.TransferEncoding)
	}
	require.Len(t, obs, n)
	require.EqualValues(t, n, snapshotQualityAttempts(q))
	require.Equal(t, ResultFailed, obs[0].Result)
	statusCode, et := 0, domain.ErrNetwork
	if frame == codexWSIneligible403Frame {
		statusCode, et = 403, domain.Err4xx
	} else if quota {
		statusCode, et = 429, domain.Err429
	}
	for _, row := range es {
		require.Equal(t, statusCode, row.StatusCode)
		require.Equal(t, et, row.ErrorType)
	}
	if !owed {
		require.Len(t, attempts, 1)
		require.Equal(t, string(et), attempts[0].ErrorType)
		require.Equal(t, statusCode, attempts[0].StatusCode)
		require.Equal(t, !quota, obs[0].AccountFatal)
		if !quota {
			if second == nil {
				require.Len(t, es, 2) // audit and exhaustion
			} else {
				require.Len(t, es, 1) // audit only
			}
			for _, row := range es {
				require.Equal(t, attempts[0].RequestID, row.RequestID)
				require.Equal(t, attempts[0].AccountID, row.AccountID)
				require.Equal(t, new(int16(1)), row.AttemptOrdinal)
			}
			require.Equal(t, attempts[0].CommitState, es[0].CommitState)
			if statusCode == 0 {
				requireCommitState(t, es[0], CommitNotSent)
			}
		}
	} else {
		require.Empty(t, attempts)
		require.Len(t, es, 1)
	}
	if second != nil {
		require.Equal(t, 200, resp.StatusCode)
		require.Equal(t, 1, second.upgradesN())
		require.Len(t, second.prewarmsSnapshot(), 1)
		require.Len(t, second.framesSnapshot(), 1)
		require.Equal(t, []string{"response.completed", ""}, sseTopLevelTypes(wire))
		require.Equal(t, 1, doneEvents)
		require.True(t, strings.HasSuffix(wire, "data: [DONE]\n\n"))
		require.Zero(t, errorEvents+failedEvents)
		require.Equal(t, ResultSuccess, obs[1].Result)
		require.Len(t, us, 1)
		require.EqualValues(t, 2, us[0].AccountID)
		require.EqualValues(t, 11, us[0].TotalTokens)
		return
	}
	require.Zero(t, doneEvents)
	if prefix == "delta" {
		require.Len(t, us, 1)
		require.Equal(t, us[0].RequestID, es[0].RequestID)
		requireCommitState(t, es[0], CommitSentAmbiguous)
	} else {
		require.Empty(t, us)
	}
	if prefix == "empty" {
		if quota {
			require.Len(t, es, 1)
			require.Equal(t, 429, status)
			require.JSONEq(t, `{"error":{"type":"rate_limit_error","message":"Rate limit exceeded. Please try again later."}}`, wire)
		} else if statusCode == 403 {
			require.Equal(t, 502, status)
			require.JSONEq(t, `{"error":{"type":"upstream_error","message":"upstream rejected request"}}`, wire)
			requireCommitState(t, es[1], CommitUpstreamResponded)
		} else {
			require.Equal(t, 502, status)
			require.JSONEq(t, `{"error":{"type":"upstream_error","message":"Upstream request failed"}}`, wire)
			requireCommitState(t, es[1], CommitNotSent)
		}
		return
	}
	require.Equal(t, 200, status)
	if prefix == "heartbeat" {
		requireCommitState(t, es[len(es)-1], CommitUpstreamResponded)
	}
	if owed && crossed {
		require.Zero(t, errorEvents+failedEvents)
	} else {
		require.Equal(t, 1, errorEvents)
		require.Equal(t, 1, failedEvents)
		require.Less(t, strings.Index(wire, "event: error\n"), strings.Index(wire, "event: response.failed\n"))
		require.True(t, strings.HasSuffix(wire, "\n\n"))
	}
}

func TestWSFinalCancelDuringAction(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{{"fatal", codexWSIneligibleFrame}, {"quota", wsErrFrame429}} {
		for _, prefix := range []string{"empty", "heartbeat", "delta"} {
			for _, mode := range []string{"cancel", "expire_cancel"} {
				t.Run(tc.name+"/"+prefix+"/"+mode, func(t *testing.T) {
					runFinalCancel(t, tc.frame, prefix, mode, 0)
				})
			}
		}
	}
	t.Run("heartbeat_expired_before_verdict", testFinalHeartbeatExpired)
	t.Run("ingress_deadline", testFinalIngressDeadline)
}

// Cancellation during a quota action stops even a final, non-retryable
// rejection. The recovery path must not be the only disconnect check.
func TestWSFinalQuotaStop(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		limit       int
	}{
		{"limit_1", wsErrFrame429, 1},
		{"limit_2", wsErrFrame429, 2},
		{"veto_400", wsQuotaOuterRisk, 2}, // terminal 400 before quota projection
	} {
		t.Run(tc.name, func(t *testing.T) {
			runFinalCancel(t, tc.frame, "empty", "cancel", tc.limit)
		})
	}
	// Keep Done live past the actual deadline. No forced disconnect or
	// second dispatch is needed to observe the ingress stop at report time.
	for _, mode := range []string{"elapsed_before_done", "live_deadline"} {
		t.Run(mode, func(t *testing.T) {
			rt, ws := finalRefusal(t, wsErrFrame429, "empty", nil)
			var parent reviewLagContext
			f, check := finalActionFixture(t, rt, 2, true, func() {
				require.True(t, time.Now().Before(parent.d))
				if mode == "elapsed_before_done" {
					<-time.After(time.Until(parent.d))
				}
				require.NoError(t, parent.Err())
			})
			f.cfg.FailoverAttempts = 1
			q, flow := wireObserverHarness(t, f.Proxy)
			w := &reviewReceiptWriter{ResponseRecorder: httptest.NewRecorder()}
			parent = reviewLagContext{t.Context(), time.Now().Add(time.Second)}
			AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(parent))
			check()
			require.NoError(t, parent.Err())
			require.Len(t, ws.framesSnapshot(), 1)
			f.requireOneReservation(t, 10)
			require.Zero(t, f.sched.RuleEventsSubmitted())
			require.Zero(t, q.GlobalInflight())
			obs := flow.snapshot()
			require.Len(t, obs, 1)
			require.Equal(t, ResultFailed, obs[0].Result)
			require.EqualValues(t, 429, obs[0].HTTPStatus)
			attempts := f.attempts.snapshot()
			require.Len(t, attempts, 1)
			require.Equal(t, 429, attempts[0].StatusCode)
			require.Equal(t, string(domain.Err429), attempts[0].ErrorType)
			if mode == "live_deadline" {
				require.Equal(t, 429, w.Code)
				require.Contains(t, w.Body.String(), domain.ResponsesQuotaMessage)
				require.Equal(t, domain.Err429, f.drain(t, 1, 429).ErrorType)
				return
			}
			require.False(t, time.Now().Before(parent.d))
			require.Zero(t, w.headers+w.writes+w.flushes)
			require.Empty(t, w.Body.String())
			row := f.drain(t, 1, 499)
			require.Equal(t, domain.ErrAbort, row.ErrorType)
			require.Nil(t, row.Stream)
		})
	}
}

func runFinalCancel(t *testing.T, frame, prefix, mode string, limit int) {
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &pressureFlushGate{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	close(w.release)
	rt, first := finalRefusal(t, frame, prefix, w.first)
	var budget context.Context
	var expire context.CancelFunc
	var live, crossed bool
	quota := frame == wsErrFrame429 || frame == wsQuotaOuterRisk
	n := 2
	if quota && limit == 0 {
		n = 1 // keep the single-account cancellation controls independent of successors
	}
	f, check := finalActionFixture(t, rt, n, quota, func() {
		live = budget.Err() == nil
		if live && mode == "expire_cancel" {
			expire()
			crossed = budget.Err() == context.DeadlineExceeded && context.Cause(budget) == errGatewayUpstreamTimeout
		}
		cancel()
	})
	w.Code = 0 // distinguish no header write from an empty 200
	if limit > 0 {
		f.cfg.FailoverAttempts = limit
	}
	f.streamBudget = func(ctx context.Context) (context.Context, context.CancelFunc) {
		if mode == "expire_cancel" {
			b := newH7BudgetCtx(ctx)
			budget, expire = b, b.trigger
		} else {
			budget, expire = context.WithTimeoutCause(ctx, 15*time.Second, errGatewayUpstreamTimeout)
		}
		return budget, expire
	}
	q, flow := wireObserverHarness(t, f.Proxy)
	if prefix == "heartbeat" {
		f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
	}
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest).WithContext(parent))
	us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
	f.requireReleased(t)
	check()
	obs, attempts := flow.snapshot(), f.attempts.snapshot()
	pipeline := quota && prefix == "empty"
	t.Logf("action=1 live=%t crossed=%t parent=%v creates=%d attempts=%d errors=%d usage=%d", live, crossed, parent.Err(), len(first.framesSnapshot()), len(attempts), len(es), len(us))
	require.Equal(t, !pipeline, live)
	require.Equal(t, live && mode == "expire_cancel", crossed)
	require.ErrorIs(t, parent.Err(), context.Canceled)
	require.Len(t, first.framesSnapshot(), 1)
	require.Zero(t, q.GlobalInflight())
	require.Zero(t, f.observationRejected.Load())
	require.Zero(t, f.sched.RuleEventsSubmitted())
	require.Len(t, obs, 1)
	require.Len(t, es, 1)
	require.NotContains(t, w.Body.String(), "event: error")
	require.NotContains(t, w.Body.String(), "response.failed")
	require.NotContains(t, w.Body.String(), "[DONE]")
	if pipeline { // caller is gone: preserve the attempt even when recovery stops
		require.Equal(t, ResultFailed, obs[0].Result)
		require.EqualValues(t, 429, obs[0].HTTPStatus)
		require.Len(t, attempts, 1)
		require.Equal(t, 429, attempts[0].StatusCode)
		require.Equal(t, string(domain.Err429), attempts[0].ErrorType)
		require.EqualValues(t, 1, attempts[0].Ordinal)
		require.EqualValues(t, 10, attempts[0].AccountID)
		require.Equal(t, attempts[0].RequestID, es[0].RequestID)
		require.Empty(t, us)
		require.Len(t, f.accounts, n)
		if n == 2 {
			ri, ok := f.sched.Runtime(11)
			require.True(t, ok)
			require.Nil(t, ri.LastUsedAt)
		}
		t.Logf("limit=%d attempt=429 final=%d/%s status=%d bytes=%d", f.cfg.FailoverAttempts, es[0].StatusCode, es[0].ErrorType, w.Code, w.Body.Len())
		require.Equal(t, 499, es[0].StatusCode)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		require.Zero(t, w.Code)
		require.False(t, w.Flushed)
		require.Empty(t, w.Body.String())
		return
	}
	require.Equal(t, ResultClientCancel, obs[0].Result)
	require.Zero(t, snapshotQualityAttempts(q))
	require.Empty(t, attempts)
	require.Equal(t, 200, es[0].StatusCode)
	require.Equal(t, domain.ErrAbort, es[0].ErrorType)
	if prefix == "delta" {
		require.Contains(t, w.Body.String(), retryDelta)
		require.Len(t, us, 1)
		require.Equal(t, es[0].RequestID, us[0].RequestID)
		requireCommitState(t, us[0], CommitResponseStarted)
		requireCommitState(t, es[0], CommitResponseStarted)
	} else {
		require.Equal(t, prefix == "heartbeat", strings.HasPrefix(w.Body.String(), ": keepalive\n"))
		if prefix == "empty" {
			require.Empty(t, w.Body.String())
		}
		require.Empty(t, us)
		requireCommitState(t, es[0], CommitNotSent)
	}
}

// A committed stream without a live write budget at the decision point
// stays in the caller. A later timeout during the verdict is different.
func testFinalHeartbeatExpired(t *testing.T) {
	var g finalReadGate
	w := &pressureFlushGate{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	close(w.release)
	ws := &codexWSUpstream{last: 200, onCreate: func(c *websocket.Conn) {
		select {
		case <-w.first:
		case <-time.After(3 * time.Second):
			t.Error("missing heartbeat")
			return
		}
		g.armed.Store(true)
		if err := c.Write(t.Context(), websocket.MessageText, []byte(codexWSIneligibleFrame)); err != nil {
			t.Error(err)
		}
	}}
	rt := newFirstFrameGuardTransport(t, newCodexWSServer(t, ws).URL)
	f, check := finalActionFixture(t, rt, 2, false, func() {
		require.True(t, g.fired.Load())
		require.ErrorIs(t, context.Cause(&g), errGatewayUpstreamTimeout)
	})
	f.cfg.StreamKeepaliveInterval = 100 * time.Millisecond
	f.streamBudget = g.budget
	AIRouter(f.Proxy).ServeHTTP(w, contResponsesReq(retryRequest))
	check()
	require.Len(t, ws.framesSnapshot(), 1)
	require.True(t, strings.HasPrefix(w.Body.String(), ": keepalive\n"))
	require.Empty(t, sseTopLevelTypes(w.Body.String()))
	row := f.drain(t, 0, 0)
	require.Equal(t, domain.ErrNetwork, row.ErrorType)
	requireCommitState(t, row, CommitUpstreamResponded)
}

func testFinalIngressDeadline(t *testing.T) {
	up, ws := newCodexWSScriptUpstream(t, retryDelta, codexWSIneligibleFrame)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		f, check := finalActionFixture(t, pressureUpgrade(up.Config.Handler), 1, false, func() {
			require.NoError(t, ctx.Err())
			<-ctx.Done()
		})
		q, flow := wireObserverHarness(t, f.Proxy)
		w := f.serve(contResponsesReq(retryRequest).WithContext(ctx))
		check()
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		require.Len(t, ws.framesSnapshot(), 1)
		require.Contains(t, w.Body.String(), retryDelta)
		require.NotContains(t, w.Body.String(), "event: error")
		require.Empty(t, flow.snapshot()) // 0c: not a context.Canceled observation
		require.Zero(t, q.GlobalInflight())
		require.Empty(t, f.attempts.snapshot())
		us, es := drainSurface(t, f.Proxy, &f.logs, &f.errs)
		f.requireReleased(t)
		require.Len(t, us, 1)
		require.Len(t, es, 1)
		require.Equal(t, domain.ErrAbort, es[0].ErrorType)
		require.Equal(t, 200, es[0].StatusCode)
		requireCommitState(t, es[0], CommitResponseStarted)
	})
}
