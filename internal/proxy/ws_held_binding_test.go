// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// Only the binding that had finished when C arrived can advance to C.
// The other can finish later and take D, even if C is still open.
func TestWSRoundHeldSuccessor(t *testing.T) {
	for _, sent := range []bool{true, false} {
		for _, mode := range []string{"before D", "after D", "keep C", "both on C", "cancel"} {
			t.Run(fmt.Sprintf("sent=%t/%s", sent, mode), func(t *testing.T) {
				p, logs, errs, quota, key := roundBillingProxy(t, "")
				env := &roundBillingEnv{p: p, usage: logs, errs: errs, quota: quota}
				sel, err := p.sched.Select(10, domain.FormatOpenAIResponsesWS, "gpt-4o")
				require.NoError(t, err)
				t.Cleanup(sel.HandleOrDetached().Release)
				tr := &firstWriteFailTransport{}
				first, second := roundWireCompleted("a", 3, 2), roundWireCompleted("b", 8, 5)
				want := []int64{0, 13, 17}
				if !sent {
					sel.CredentialType = credential.TypeSIWC
					tr.err = io.ErrClosedPipe
					first, second = second, first
					want = []int64{5, 17}
				}
				if mode == "keep C" {
					first, second = second, first // same replies, opposite verdict
				}
				keepC := mode == "keep C" || mode == "both on C"
				if keepC {
					want[len(want)-1] = 11
				} else if mode == "cancel" {
					want = want[:len(want)-1]
				}
				var waited, accepted bool
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.WithValue(t.Context(), ctxKeyReqMeta{}, &reqMeta{meta: projectKey(key)}))
					defer cancel()
					r := newRound("ws", time.Now())
					observe := func(f []byte) bool {
						if !r.observeWSFrame(p, ctx, sel, "gpt-4o", 10, f) {
							return false
						}
						r.noteFirstBusinessFrame()
						r.businessN++
						return true
					}
					resolve := func() {
						if e := r.ws.raced; e != nil {
							r.resolveRaced(p, ctx, sel, "gpt-4o", 10, <-e.verdict)
						}
					}
					require.True(t, observe(roundWireCreated("a")))
					w := &wsGatedWrite{wsRelayTransport: tr, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
					writeCtx, stop := context.WithCancel(t.Context())
					defer stop()
					done := make(chan error, 1)
					go func() { done <- r.ws.creates.write(writeCtx, w, websocket.MessageText, []byte(wsRoundCreate), 0, nil) }()
					<-w.started
					require.True(t, observe(roundWireCreated("b")))
					observe(first)
					if mode == "both on C" {
						observe(second)
					}
					require.True(t, observe(roundWireCreated("c")))
					got := make(chan bool, 1)
					noWait := func(f []byte) {
						t.Helper()
						go func() { got <- observe(f) }()
						synctest.Wait()
						require.Len(t, got, 1, "%s must not wait for Write", f)
						require.False(t, <-got, "%s", f)
					}
					if mode == "keep C" {
						noWait(roundWireCreated("other")) // neither binding is finished
					}
					if mode != "both on C" {
						observe(second)
					}
					if mode == "keep C" {
						for _, id := range []string{"a", "b", "c", " "} {
							noWait(roundWireCreated(id))
						}
					}
					require.Zero(t, p.sched.RuleEventsSubmitted())
					require.Zero(t, env.consumed())
					if mode == "before D" {
						close(w.release)
						require.ErrorIs(t, <-done, tr.err)
						resolve()
					}
					go func() { got <- observe(roundWireCreated("d")) }()
					synctest.Wait()
					waited = len(got) == 0
					if mode == "cancel" {
						cancel()
						synctest.Wait()
						require.Len(t, got, 1, "cancellation must unblock the reader before Write returns")
					}
					if mode != "before D" {
						close(w.release)
						require.ErrorIs(t, <-done, tr.err)
					}
					accepted = <-got
					resolve() // relay also drains a verdict on cancellation
					if mode != "cancel" {
						observe(roundWireCompleted("d", 10, 7))
					}
					if keepC {
						observe(roundWireCompleted("c", 7, 4))
					}
				})
				u, e := env.drain(t)
				require.Len(t, u, len(want))
				var cost int64
				for i, n := range want {
					row := roundRowOf(t, u, i+1)
					require.Equal(t, n, row.TotalTokens)
					cost += row.Cost
				}
				require.Positive(t, cost)
				require.Equal(t, cost, env.consumed())
				require.Equal(t, cost, roundQuotaSum(quota))
				if sent {
					require.Len(t, e, 1)
					require.Equal(t, roundRowOf(t, u, 1).RequestID, e[0].RequestID)
					require.Equal(t, domain.ErrNetwork, e[0].ErrorType)
				} else {
					require.Empty(t, e)
				}
				require.EqualValues(t, len(e), p.sched.RuleEventsSubmitted())
				require.Equal(t, mode != "before D" && mode != "both on C", waited)
				require.Equal(t, mode == "before D" || mode == "after D", accepted)
			})
		}
	}
}

func TestWSRoundHeldLegacy(t *testing.T) {
	a, b := roundWireCreated("a"), roundWireCreated("b")
	completed := roundWireCompleted("a", 3, 2)
	named := []byte(`{"type":"error","response_id":"a","error":{"message":"opaque"}}`)
	anon := []byte(`{"type":"error","error":{"message":"opaque"}}`)
	for _, tc := range []struct {
		name   string
		frames [][]byte
		sent   bool
		status int
		et     domain.ErrorType
	}{
		{"no takeover", [][]byte{named, completed}, false, 200, domain.ErrNone},
		{"named", [][]byte{b, named, completed}, false, 200, domain.ErrNone},
		{"anonymous", [][]byte{b, anon, completed}, false, 200, domain.ErrNone},
		{"after C", [][]byte{b, roundWireCompleted("b", 8, 5), roundWireCreated("c"), named, completed}, false, 200, domain.ErrNone},
		{"no completion", [][]byte{b, named}, false, 0, domain.Err5xx},
		{"status", [][]byte{b, []byte(`{"type":"error","response_id":"a","status":422}`), completed}, false, 422, domain.Err4xx},
		{"code", [][]byte{b, []byte(`{"type":"error","response_id":"a","code":"context_length_exceeded"}`), completed}, false, 400, domain.Err4xx},
		{"failed", [][]byte{b, []byte(`{"type":"response.failed","response_id":"a"}`), completed}, false, 0, domain.Err5xx},
		{"rejected", [][]byte{b, []byte(`{"type":"response.rejected","response_id":"a"}`), completed}, false, 0, domain.Err5xx},
		{"cancelled", [][]byte{b, []byte(`{"type":"response.cancelled","response_id":"a"}`), completed}, false, 200, domain.ErrAbort},
		{"confirmed second", [][]byte{b, anon, completed, roundWireCompleted("b", 8, 5)}, true, 0, domain.Err5xx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft := &fakeTransport{replyAfterWrite: make(chan struct{}), readQueue: []fakeRead{roundText(a)}}
			for _, f := range tc.frames {
				ft.readQueue = append(ft.readQueue, roundText(f))
			}
			ft.readQueue = append(ft.readQueue, roundCloseNormal())
			tr := &firstWriteFailTransport{wsRelayTransport: ft}
			if !tc.sent {
				tr.err = io.ErrClosedPipe
			}
			w := &wsGatedWrite{wsRelayTransport: tr, writes: 1, started: make(chan struct{}), release: make(chan struct{})}
			env, c, _ := newRoundBillingEnv(t, w, nil, "")
			next := func() {
				t.Helper()
				select {
				case ft.replyAfterWrite <- struct{}{}:
				case <-time.After(5 * time.Second):
					t.Fatal("upstream reader stalled")
				}
			}
			next() // first create already sent
			require.Equal(t, a, readResponsesWSFrame(t, c))
			require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(wsRoundCreate)))
			select {
			case <-w.started:
			case <-time.After(5 * time.Second):
				t.Fatal("second write did not start")
			}
			for _, f := range tc.frames {
				next()
				require.Equal(t, f, readResponsesWSFrame(t, c))
			}
			next() // next Read fences the last downstream Write
			close(w.release)
			readResponsesWSClose(t, c, websocket.StatusNormalClosure)
			require.True(t, (<-env.out).handled)
			u, e := env.drain(t)
			if tc.et == domain.ErrNone {
				require.Len(t, u, 1)
				require.EqualValues(t, 5, u[0].TotalTokens, "type=%s, errors=%d, health=%d", u[0].ErrorType, len(e), env.p.sched.RuleEventsSubmitted())
				require.Equal(t, tc.status, u[0].StatusCode)
				require.Empty(t, e)
				require.Zero(t, env.p.sched.RuleEventsSubmitted())
				return
			}
			last := 1
			if tc.sent {
				last = 2
				require.Equal(t, domain.ErrNetwork, roundRowOf(t, e, 1).ErrorType)
			}
			require.Len(t, u, last)
			require.Len(t, e, last)
			row := roundRowOf(t, e, last)
			require.Equal(t, roundRowOf(t, u, last).RequestID, row.RequestID)
			require.Equal(t, tc.et, row.ErrorType)
			require.Equal(t, tc.status, row.StatusCode)
			require.Zero(t, row.TotalTokens)
			if tc.name == "no completion" {
				require.Equal(t, new("opaque"), row.ErrorMessage)
			}
			if tc.et == domain.ErrAbort {
				require.Zero(t, env.p.sched.RuleEventsSubmitted())
			} else {
				require.EqualValues(t, last, env.p.sched.RuleEventsSubmitted())
			}
		})
	}
}
