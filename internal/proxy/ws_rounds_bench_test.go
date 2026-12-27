// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

func openWSRound(tb testing.TB, p *Proxy, sel *api.Selection) *round {
	r := newRound("ws", time.Now())
	require.True(tb, r.observeWSFrame(p, tb.Context(), sel, sel.Model, 10, roundWireCreated("rsp_1")))
	return r
}

func TestWSRoundOpenDeltaZeroAlloc(t *testing.T) {
	ctx, p, sel := t.Context(), &Proxy{}, selForWSReport()
	sel.CredentialType = credential.TypeSIWC
	r := openWSRound(t, p, sel)
	for _, frame := range [][]byte{[]byte(codexWSContentDeltaFrame), benchFrame(64 << 10)} {
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			if !r.observeWSFrame(p, ctx, sel, sel.Model, 10, frame) {
				t.Fatal("open round lost delta")
			}
		}), "delta bytes: %d", len(frame))
	}
	require.Equal(t, RoundOpen, r.state)
	require.Equal(t, 1, r.index)
}

// BenchmarkWSRounds measures gateway dispatch, not socket I/O or SDK shaping.
// Open deltas exclude setup. Lifecycle cases include create writes, TTFT, round
// IDs and log construction, without a live recorder, scheduler or billing store.
func BenchmarkWSRounds(b *testing.B) {
	p, sel := &Proxy{}, selForWSReport()
	sel.CredentialType = credential.TypeSIWC
	delta := []byte(codexWSContentDeltaFrame)
	for _, tc := range []struct {
		name  string
		frame []byte
	}{
		{"open/short", delta},
		{"open/64KiB", benchFrame(64 << 10)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx, r := b.Context(), openWSRound(b, p, sel)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if !r.observeWSFrame(p, ctx, sel, sel.Model, 10, tc.frame) {
					b.Fatal("open round lost delta")
				}
			}
		})
	}

	create, quota := []byte(convWSFrame1), []byte(wsQuotaPayloadFrame)
	var created, completed [4][]byte
	for i := range created {
		id := "rsp_" + strconv.Itoa(i+1)
		created[i] = roundWireCreated(id)
		completed[i] = roundWireCompleted(id, int64(i+3), 2)
	}
	// The two four-round cases differ only in deltas per round.
	for _, tc := range []struct {
		name           string
		rounds, deltas int
		fail           bool
	}{
		{"success", 1, 1, false},
		{"success_x4", len(created), 1, false},
		{"stream_x4", len(created), 128, false},
		{"quota", 1, 1, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx, up := b.Context(), &firstWriteFailTransport{}
			req := httptest.NewRequestWithContext(ctx, "GET", "/v1/responses", nil)
			r := newRound("ws", time.Now())
			initial := *r // reuse the connection's counters, not prior round state
			deliver := func(frame []byte) {
				if !r.observeWSFrame(p, ctx, sel, sel.Model, 10, frame) {
					b.Fatal("lost business frame")
				}
				if r.ttft == nil {
					ms := time.Since(r.StartedAt).Milliseconds()
					r.ttft = &ms
				}
				r.businessN++
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				*r = initial
				for i := range tc.rounds {
					up.failed.Store(false) // first Write returns nil without recording a copy
					if i == 0 {
						first := prepareWSFirstFrame(attemptState{first: create}, sel, sel.Model, false)
						if err := relayWSFirstFrame(up, req, websocket.MessageText, first); err != nil {
							b.Fatal(err)
						}
					} else if err := r.writeNextWSCreate(ctx, up, sel, create); err != nil {
						b.Fatal(err)
					}
					deliver(created[i])
					for range tc.deltas {
						deliver(delta)
					}
					if tc.fail {
						if r.observeWSFrame(p, ctx, sel, sel.Model, 10, quota) || r.state != RoundAborted || !r.billingSettled || r.businessN != 2 {
							b.Fatal("quota error did not abort the delivered round")
						}
						continue
					}
					deliver(completed[i])
					if r.index != i+1 || r.state != RoundCompletedWithUsage || !r.billingSettled || r.businessN != tc.deltas+2 || r.usage.it != int64(i+3) || r.usage.ot != 2 {
						b.Fatalf("round %d: state=%s settled=%t frames=%d tokens=%d/%d", r.index, r.state, r.billingSettled, r.businessN, r.usage.it, r.usage.ot)
					}
				}
			}
			b.StopTimer()
			if !up.failed.Load() {
				b.Fatal("last create did not reach transport.Write")
			}
		})
	}
}

// Sweeping an unchanged health view must not create a per-ticket history.
func TestQuotaWSTicketAllocs(t *testing.T) {
	hr := newHealthReadback(t)
	s, _ := newWSRoundSession(t, credential.TypeSIWC, 4)
	f := admissionFixture{Proxy: s.p}
	sel, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
	first := scheduler.QuotaSource(sel)
	require.NotNil(t, first)
	ctx := t.Context()
	require.NoError(t, hr.h.Sync(ctx))
	second, ok := s.p.sched.NextQuotaRound(sel)
	require.True(t, ok)
	require.NotNil(t, second)
	up, c := &firstWriteFailTransport{}, &wsCreates{accountID: sel.AccountID}
	send := func(origin *scheduler.QuotaOrigin) {
		up.failed.Store(false)
		if err := c.write(ctx, up, websocket.MessageText, nil, 0, origin); err != nil {
			t.Fatal(err)
		}
	}
	require.Zero(t, testing.AllocsPerRun(500, func() {
		send(first)
		send(second)
		for range 2 {
			ok, verdict, _, origin := c.claim()
			if !ok || verdict != nil || origin == nil {
				t.Fatal("lost confirmed source")
			}
		}
	}))

	// Keep two tickets outstanding. Retaining each consumed origin here would
	// pin the entire history of account-clear maps on a long-lived socket.
	send(second)
	send(second)
	for range 5 {
		_, err := hr.h.ClearAccount(ctx, sel.AccountID)
		require.NoError(t, err)
		current, ok := s.p.sched.NextQuotaRound(sel)
		require.True(t, ok)
		send(current)
		ok, _, _, _ = c.claim()
		require.True(t, ok)
		for b := c.older.Load(); b != nil; b = b.older {
			require.Greater(t, b.through, c.consumed.Load(), "retained an already consumed source")
		}
	}
}

func TestQuotaWSRacedRoundSize(t *testing.T) {
	if strconv.IntSize == 64 {
		// A larger checkpoint moves a raced create from 480 to 512 B/op.
		require.LessOrEqual(t, reflect.TypeFor[wsRacedRound]().Size(), uintptr(480))
	}
}
