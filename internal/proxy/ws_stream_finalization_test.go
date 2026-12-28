// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

// Return at headers so the peer can synchronize with a real client read.
func finalH1(t *testing.T, p *Proxy, expired chan struct{}) (*http.Response, <-chan struct{}, error) {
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
	req, err := http.NewRequest(http.MethodPost, peer.URL+"/v1/responses", strings.NewReader(retryRequest))
	require.NoError(t, err)
	req.Header = contResponsesReq(retryRequest).Header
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
			var live, crossed, armed bool
			f.pipelineFlowAppend = func(o AttemptOutcome) {
				flow.append(o)
				b := budget.Load()
				live = b != nil && b.Err() == nil
				if mode != "fast" && live {
					b.trigger() // during accounting, after the last protocol flush
					crossed = b.Err() == context.DeadlineExceeded
					select {
					case <-expired:
						armed = true
					case <-time.After(300 * time.Millisecond): // no setter if already sealed
					}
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
			armed = armed || len(expired) != 0
			t.Logf("WS → H1: crossed=%t events=%q bytes=%d usage=1 errors=%d expired=%t readErr=%v", crossed, types, len(data), len(es), armed, readErr)
			require.NoError(t, readErr, "complete H1 footer after all SSE frames")
			require.False(t, armed)
		})
	}
}
