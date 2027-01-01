// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/egress"
)

func drainFixture(t *testing.T, expired bool) (*reentryLoader, reentryBackstop, *sdkbridge.BPS) {
	t.Helper()
	l := &reentryLoader{current: reentryBPS(t, 1), peer: reentryBPS(t, 2)}
	l.current.Ext.BindingID = 51
	if expired {
		enc := base64.RawURLEncoding.EncodeToString
		l.current.Ext.CodexOAuthToken = new(enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc([]byte(`{"chatgpt_account_id":"test","exp":1}`)) + ".sig")
	}
	reentryProxies(t, l.current)
	b := startReentryBackstop(t, l, 0)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	return l, b, sdkbridge.NewBPSWithTable(rdb, b.gate.bps.(*sdkbridge.BPSClientTable), func(sdkbridge.CredentialFailure) {
		t.Error("local loan rejection reported as an upstream failure")
	})
}

func TestReentryBPSDrain(t *testing.T) {
	l, b, adapter := drainFixture(t, false)
	plan, err := b.NewAttemptPlan(scheduler.AttemptPlanIdentity{}, scheduler.RouteRefFor(10, string(domain.FormatOpenAIResponses), "m"), scheduler.Execution{}, scheduler.Eligibility{})
	require.NoError(t, err)
	sel, _, err := b.ReserveAttempt(&plan)
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.True(t, scheduler.NeedsEgressChoice(&plan))
	primary := b.pool.For(l.current.Proxy.EgressSpec())
	backup := b.pool.For(l.current.AdditionalProxies[0].EgressSpec())
	prior := b.View()
	l.current = reentryBPS(t, 3)
	l.current.Ext.BindingID = 51
	require.NoError(t, b.InvalidateAllSync())
	waitFlush(t, func() bool { return b.View() != prior })
	require.False(t, primary.Detached(), "confirmed lease lost its primary before Prepare")
	require.False(t, backup.Detached())
	require.NoError(t, scheduler.FinalizeEgress(&plan, sel, scheduler.EgressHint{Hash: 1, Set: true}))
	require.Same(t, backup, sel.Egress)
	source := sdkbridge.BPSRequestSource{Credential: sel.Handle.Credential(), Format: sel.Format, Egress: sel.Egress}
	_, err = adapter.Prepare(t.Context(), source)
	require.ErrorIs(t, err, sdkbridge.ErrBPSEgressRequired)
	source.Loan = scheduler.BPSLoanFor(sel)
	p, err := adapter.Prepare(t.Context(), source)
	require.NoError(t, err, "confirmed lease lost its table membership before Prepare")
	require.Same(t, backup, p.Egress())
	sel.Handle.Release()
	sel.Handle.Release()
	_, err = adapter.Prepare(t.Context(), source)
	require.Error(t, err)
	b.tick(t)
	require.False(t, primary.Detached(), "Prepared still owns the refresh path")
	require.False(t, backup.Detached())
	require.NoError(t, p.Close())
	require.NoError(t, p.Close())
	require.False(t, primary.Detached(), "release alone does not close connections")
	b.tick(t)
	require.True(t, primary.Detached())
	require.True(t, backup.Detached())
	require.Equal(t, uint64(3), b.gate.applied.Load())
	b.tick(t)
	require.Equal(t, uint64(3), b.gate.applied.Load(), "no empty retirement batches")
	require.EqualValues(t, 2, l.full.Load())
	b.prepareSelected(10, 3, domain.FormatOpenAIResponses, 2)
	b.prepareSelected(20, 2, domain.FormatOpenAIResponsesWS, 2)
}

// Use the pool's real HTTP clients, each pinned to a distinct loopback TLS
// server. One completed SDK operation must open and drain each socket once.
func drainLine(t *testing.T, client *http.Client, send http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	closed := new(atomic.Int32)
	up := httptest.NewUnstartedServer(send)
	up.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed.Add(1)
		}
	}
	up.StartTLS()
	t.Cleanup(up.Close)
	tr := up.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
	}
	client.Transport = tr
	return closed
}

func TestReentryBPSDrainLoopback(t *testing.T) {
	for _, phase := range []string{"before_prepare", "prepared", "refresh", "stream", "ws", "ws_before_prepare", "continuous", "chain"} {
		t.Run(phase, func(t *testing.T) {
			l, b, adapter := drainFixture(t, true)
			ctx, cancel := context.WithCancel(b.gate.ctx)
			defer cancel()
			entered, resume := make(chan struct{}), make(chan struct{})
			hold := func(at string) {
				if phase == at {
					close(entered)
					select {
					case <-resume:
					case <-ctx.Done():
					}
				}
			}
			var refresh, calls, wsClosed atomic.Int32
			primary := b.pool.For(l.current.Proxy.EgressSpec())
			backup := b.pool.For(l.current.AdditionalProxies[0].EgressSpec())
			// X,Y → Z,Y keeps Y's client and moves Auth to Z. Removing that
			// successor before the first refresh must leave X usable again.
			changed := *l.current
			z := *changed.Proxy
			z.Port = 8003
			changed.Proxy = &z
			refreshVia := primary
			if phase == "continuous" {
				refreshVia = b.pool.For(z.EgressSpec())
			}
			primaryClosed := drainLine(t, refreshVia.HTTP(), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/oauth/token" || refresh.Add(1) != 1 {
					t.Error("unexpected request or repeated refresh on original primary")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				hold("refresh")
				_, _ = io.WriteString(w, `{"access_token":"refreshed","refresh_token":"refresh-2","expires_in":3600}`)
			})
			ws := phase == "ws" || phase == "ws_before_prepare"
			format := domain.FormatOpenAIResponses
			if ws {
				format = domain.FormatOpenAIResponsesWS
			}
			const completed = `{"type":"response.completed","response":{"id":"done","status":"completed","output":[]}}`
			backupClosed := drainLine(t, backup.HTTP(), func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					t.Error("replayed original business request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if ws {
					peer, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"responses"}, OriginPatterns: []string{"bps.openai.com"}})
					if err != nil {
						t.Error("loopback upgrade failed")
						return
					}
					defer peer.CloseNow()
					if _, _, err = peer.Read(ctx); err != nil {
						t.Error("missing business frame")
						return
					}
					hold("ws")
					if err := peer.Write(ctx, websocket.MessageText, []byte(completed)); err != nil {
						t.Error("terminal write failed")
					}
					if _, _, err := peer.Read(ctx); err != nil && ctx.Err() == nil {
						wsClosed.Add(1)
					}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if phase == "stream" {
					_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"done\"}}\n\n")
					w.(http.Flusher).Flush()
					hold("stream")
				}
				_, _ = io.WriteString(w, "event: response.completed\ndata: "+completed+"\n\n")
			})
			plan, err := b.NewAttemptPlan(scheduler.AttemptPlanIdentity{}, scheduler.RouteRefFor(10, string(format), "m"), scheduler.Execution{}, scheduler.Eligibility{})
			require.NoError(t, err)
			sel, _, err := b.ReserveAttempt(&plan)
			require.NoError(t, err)
			defer sel.Handle.Release()
			require.NoError(t, scheduler.FinalizeEgress(&plan, sel, scheduler.EgressHint{Hash: 1, Set: true}))
			require.Same(t, backup, sel.Egress)
			completedCall := make(chan struct{})
			go func() {
				defer close(completedCall)
				hold("before_prepare")
				hold("ws_before_prepare")
				p, err := adapter.Prepare(ctx, sdkbridge.BPSRequestSource{Loan: scheduler.BPSLoanFor(sel), Credential: sel.Handle.Credential(), Format: format, Egress: sel.Egress})
				if err != nil || p.Egress() != backup || p.AccountID() != 1 {
					t.Error("lost original membership or exit")
					return
				}
				defer p.Close()
				hold("prepared")
				hold("continuous")
				hold("chain")
				body := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
				switch {
				case ws:
					stream, err := p.DialFrame(ctx, []byte(`{"type":"response.create","model":"gpt-6-astra","input":"hi"}`))
					if err != nil {
						t.Error("loopback WS dial failed")
						return
					}
					defer stream.CloseNow()
					_, frame, err := stream.Read(ctx)
					if err != nil || !strings.Contains(string(frame), "response.completed") {
						t.Error("lost WS terminal")
					}
				case phase == "stream":
					r, err := p.StreamBody(ctx, body)
					if err != nil {
						t.Error("stream failed")
						return
					}
					defer r.Body.Close()
					data, err := io.ReadAll(r.Body)
					if err != nil || !strings.Contains(string(data), "response.completed") {
						t.Error("lost HTTP terminal")
					}
				default:
					out, err := p.Responses(ctx, body)
					if err != nil || !strings.Contains(string(out.Raw), "done") {
						t.Error("lost aggregate response")
					}
				}
			}()
			select {
			case <-entered:
			case <-completedCall:
				t.Fatal("operation stopped before the handoff barrier")
			case <-ctx.Done():
				t.Fatal("handoff barrier deadline")
			}
			gen := uint64(1)
			publish := func(next *domain.Account) {
				t.Helper()
				prior := b.View()
				l.current = next
				require.NoError(t, b.InvalidateAllSync())
				waitFlush(t, func() bool { return b.View() != prior })
				gen++
				_, allowed := b.AdmitNextRound(sel)
				require.Equal(t, next.ID == sel.AccountID, allowed)
				require.False(t, primary.Detached())
				require.False(t, backup.Detached())
				b.prepareSelected(10, next.ID, format, gen)
				b.prepareSelected(20, 2, format, gen)
			}
			if phase == "chain" || phase == "continuous" {
				publish(&changed)
			}
			next := reentryBPS(t, 3)
			next.Ext.BindingID = 51
			if phase != "continuous" {
				publish(next)
			}
			close(resume)
			b.gate.wait(t, completedCall)
			require.EqualValues(t, 1, refresh.Load())
			require.EqualValues(t, 1, calls.Load())
			require.Zero(t, primaryClosed.Load())
			require.Zero(t, backupClosed.Load())
			if phase == "continuous" {
				publish(next)
			}
			sel.Handle.Release()
			b.tick(t)
			waitFlush(t, func() bool { return primaryClosed.Load() == 1 && backupClosed.Load()+wsClosed.Load() == 1 })
			require.True(t, primary.Detached())
			require.True(t, backup.Detached())
		})
	}
}

func TestReentryBPSDrainSharedRefresh(t *testing.T) {
	for _, order := range []string{"older_first", "newer_first"} {
		t.Run(order, func(t *testing.T) {
			l, b, adapter := drainFixture(t, true)
			changed := *l.current
			proxy := *changed.Proxy
			proxy.Port = 8003
			changed.Proxy = &proxy
			x := b.pool.For(l.current.Proxy.EgressSpec())
			y := b.pool.For(l.current.AdditionalProxies[0].EgressSpec())
			z := b.pool.For(proxy.EgressSpec())
			var viaX, viaZ, calls atomic.Int32
			refresh := func(count *atomic.Int32) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/oauth/token" {
						t.Error("business left the reserved backup")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					count.Add(1)
					// Inside the SDK refresh window even on the next request.
					_, _ = io.WriteString(w, `{"access_token":"refreshed","refresh_token":"refresh-2","expires_in":1}`)
				}
			}
			xClosed := drainLine(t, x.HTTP(), refresh(&viaX))
			zClosed := drainLine(t, z.HTTP(), refresh(&viaZ))
			yClosed := drainLine(t, y.HTTP(), func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: response.completed\ndata: "+`{"type":"response.completed","response":{"id":"done","status":"completed","output":[]}}`+"\n\n")
			})
			prepare := func() *sdkbridge.BPSPrepared {
				t.Helper()
				plan, err := b.NewAttemptPlan(scheduler.AttemptPlanIdentity{}, scheduler.RouteRefFor(10, string(domain.FormatOpenAIResponses), "m"), scheduler.Execution{}, scheduler.Eligibility{})
				require.NoError(t, err)
				sel, _, err := b.ReserveAttempt(&plan)
				require.NoError(t, err)
				defer sel.Handle.Release()
				require.NoError(t, scheduler.FinalizeEgress(&plan, sel, scheduler.EgressHint{Hash: 1, Set: true}))
				p, err := adapter.Prepare(b.gate.ctx, sdkbridge.BPSRequestSource{Loan: scheduler.BPSLoanFor(sel), Credential: sel.Handle.Credential(), Format: sel.Format, Egress: sel.Egress})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, p.Close()) })
				require.Same(t, y, p.Egress())
				return p
			}
			publish := func(next *domain.Account) {
				t.Helper()
				prior := b.View()
				l.current = next
				require.NoError(t, b.InvalidateAllSync())
				waitFlush(t, func() bool { return b.View() != prior })
			}
			p1 := prepare()
			publish(&changed)
			p2 := prepare()
			next := reentryBPS(t, 3)
			next.Ext.BindingID = 51
			publish(next)
			b.InvalidateGroup(20) // unrelated batch while both Prepared references survive
			require.EqualValues(t, 4, b.gate.applied.Load())
			require.False(t, x.Detached() || y.Detached() || z.Detached())

			first, last := p1, p2
			if order == "newer_first" {
				first, last = p2, p1
			}
			call := func(p *sdkbridge.BPSPrepared, wantX, wantZ int32) {
				t.Helper()
				out, err := p.Responses(b.gate.ctx, []byte(`{"model":"gpt-6-astra","input":"hi"}`))
				require.NoError(t, err)
				require.Contains(t, string(out.Raw), "done")
				require.Equal(t, wantX, viaX.Load(), "refreshes via X")
				require.Equal(t, wantZ, viaZ.Load(), "refreshes via Z")
				require.Equal(t, wantX+wantZ, calls.Load(), "business calls via Y")
			}
			call(first, 0, 1)
			require.NoError(t, first.Close())
			b.tick(t)
			require.Equal(t, first == p1, x.Detached())
			require.Equal(t, first == p2, z.Detached())
			require.False(t, y.Detached())
			require.Zero(t, yClosed.Load())
			if last == p1 {
				call(last, 1, 1)
			} else {
				call(last, 0, 2)
			}
			require.NoError(t, last.Close())
			b.tick(t)
			require.True(t, x.Detached() && y.Detached() && z.Detached())
			waitFlush(t, func() bool { return xClosed.Load() == viaX.Load() && zClosed.Load() == 1 && yClosed.Load() == 1 })
		})
	}
}

func TestReentryBPSDrainLatePrepare(t *testing.T) {
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		for _, change := range []string{"K", "disjoint", "installed_only", "continuous", "epoch", "account"} {
			t.Run(string(format)+"/"+change, func(t *testing.T) {
				l, b, adapter := drainFixture(t, false)
				ctx := b.gate.ctx
				selectSource := func() (sdkbridge.BPSRequestSource, func()) {
					t.Helper()
					plan, err := b.NewAttemptPlan(scheduler.AttemptPlanIdentity{}, scheduler.RouteRefFor(10, string(format), "m"), scheduler.Execution{}, scheduler.Eligibility{})
					require.NoError(t, err)
					s, _, err := b.ReserveAttempt(&plan)
					require.NoError(t, err)
					t.Cleanup(s.Handle.Release)
					require.NoError(t, scheduler.FinalizeEgress(&plan, s, scheduler.EgressHint{Set: true}))
					return sdkbridge.BPSRequestSource{Loan: scheduler.BPSLoanFor(s), Credential: s.Handle.Credential(), Egress: s.Egress, Format: format}, s.Handle.Release
				}
				original, releaseOld := selectSource()
				x := original.Egress
				require.Same(t, b.pool.For(l.current.Proxy.EgressSpec()), x)
				next, ext, zSpec := *l.current, *l.current.Ext, *l.current.Proxy
				next.Ext = &ext
				switch change {
				case "K":
					next.IdentityRevision++
				case "disjoint", "installed_only":
					require.NoError(t, next.SetProxyIDs([]int64{zSpec.ID}))
				case "epoch":
					next.BPSAuthEpoch++
					next.Ext.BPSAuthEpoch = next.BPSAuthEpoch
				case "account":
					next.ID, next.Ext.AccountID = 3, 3
				}
				zSpec.Port = 8003
				next.Proxy = &zSpec
				z := b.pool.For(zSpec.EgressSpec())
				var viaX, viaZ atomic.Int32
				const terminal = `{"type":"response.completed","response":{"id":"done","status":"completed","output":[]}}`
				serve := func(n *atomic.Int32) http.HandlerFunc {
					return func(w http.ResponseWriter, r *http.Request) {
						n.Add(1)
						if format == domain.FormatOpenAIResponses {
							w.Header().Set("Content-Type", "text/event-stream")
							_, _ = io.WriteString(w, "event: response.completed\ndata: "+terminal+"\n\n")
							return
						}
						peer, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"responses"}, OriginPatterns: []string{"bps.openai.com"}})
						if err != nil {
							t.Error("loopback upgrade failed")
							return
						}
						defer peer.CloseNow()
						if _, _, err := peer.Read(ctx); err != nil || peer.Write(ctx, websocket.MessageText, []byte(terminal)) != nil {
							t.Error("missing WS exchange")
						}
					}
				}
				drainLine(t, x.HTTP(), serve(&viaX))
				drainLine(t, z.HTTP(), serve(&viaZ))
				call := func(p *sdkbridge.BPSPrepared) {
					t.Helper()
					if format == domain.FormatOpenAIResponses {
						out, err := p.Responses(ctx, []byte(`{"model":"gpt-6-astra","input":"hi"}`))
						require.NoError(t, err)
						require.Contains(t, string(out.Raw), "done")
						return
					}
					stream, err := p.DialFrame(ctx, []byte(`{"type":"response.create","model":"gpt-6-astra","input":"hi"}`))
					require.NoError(t, err)
					defer stream.CloseNow()
					_, frame, err := stream.Read(ctx)
					require.NoError(t, err)
					require.Contains(t, string(frame), "response.completed")
				}
				publish := func(a *domain.Account) {
					t.Helper()
					prior := b.View()
					l.current = a
					require.NoError(t, b.InvalidateAllSync())
					waitFlush(t, func() bool { return b.View() != prior })
				}
				publish(&next)
				current, releaseCurrent := selectSource()
				require.Same(t, z, current.Egress)
				first := func() *sdkbridge.BPSPrepared {
					t.Helper()
					p, err := adapter.Prepare(ctx, current)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, p.Close()) })
					call(p)
					return p
				}
				var active *sdkbridge.BPSPrepared
				if change != "installed_only" {
					active = first()
				}
				old, err := adapter.Prepare(ctx, original)
				if change == "K" || change == "disjoint" {
					if old != nil {
						t.Error("late loan took back an already activated owner")
					} else {
						require.ErrorIs(t, err, sdkbridge.ErrBPSLoanMismatch)
					}
					require.Zero(t, viaX.Load())
				} else {
					require.NoError(t, err)
					call(old)
					require.EqualValues(t, 1, viaX.Load())
				}
				require.NoError(t, old.Close())
				if change == "installed_only" {
					active = first()
				}
				releaseOld()
				b.tick(t)
				require.True(t, x.Detached(), "no provisional hold after a rejected loan")
				call(active)
				fresh := first()
				require.EqualValues(t, 3, viaZ.Load())
				require.NoError(t, fresh.Close())
				require.NoError(t, active.Close())
				releaseCurrent()
				publish(reentryBPS(t, 4))
				require.True(t, z.Detached())
			})
		}
	}
}

type returningLoan struct {
	domain.BPSLoan
	release func()
}

func (l returningLoan) MatchesBPS(cred domain.AccountCredential, final *egress.Client) bool {
	l.release()
	return l.BPSLoan.MatchesBPS(cred, final)
}

func TestReentryBPSLoanReleaseDuringBorrow(t *testing.T) {
	l, b, adapter := drainFixture(t, false)
	sel, err := b.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer sel.Handle.Release()
	loan := scheduler.BPSLoanFor(sel)
	l.current = reentryBPS(t, 3)
	l.current.Ext.BindingID = 51
	require.NoError(t, b.InvalidateAllSync())
	_, err = adapter.Prepare(t.Context(), sdkbridge.BPSRequestSource{Credential: sel.Handle.Credential(), Egress: sel.Egress,
		Format: sel.Format, Loan: returningLoan{loan, sel.Handle.Release}})
	require.ErrorIs(t, err, sdkbridge.ErrBPSLoanMismatch)
	_, _, live := loan.BPSReservation()
	require.False(t, live)
	b.tick(t)
	require.True(t, sel.Egress.Detached(), "failed recheck must also return the provisional hold")
}

func TestReentryBPSLoan(t *testing.T) {
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		for _, state := range []string{"current", "draining"} {
			for _, field := range []string{"other_exit", "upstream", "at", "rt", "expiry", "profile", "generation"} {
				t.Run(string(format)+"/"+state+"/"+field, func(t *testing.T) {
					l, b, adapter := drainFixture(t, false)
					sel, err := b.Select(10, format, "m")
					require.NoError(t, err)
					defer sel.Handle.Release()
					require.Same(t, b.pool.For(l.current.Proxy.EgressSpec()), sel.Egress)
					original := sdkbridge.BPSRequestSource{Credential: sel.Handle.Credential(), Format: format, Egress: sel.Egress, Loan: scheduler.BPSLoanFor(sel)}
					y := b.pool.For(l.current.AdditionalProxies[0].EgressSpec())
					if state == "draining" {
						l.current = reentryBPS(t, 3)
						l.current.Ext.BindingID = 51
						require.NoError(t, b.InvalidateAllSync())
					}
					bad := original
					switch field {
					case "other_exit":
						bad.Egress = y
					case "upstream":
						bad.Credential.CodexAccountID = "other"
					case "at":
						bad.Credential.OAuthToken += "x"
					case "rt":
						bad.Credential.OAuthRefreshToken += "x"
					case "expiry":
						bad.Credential.OAuthExpiresAt = new(time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC))
					case "profile":
						bad.Credential.BPSProfile = l.peer.Ext.BPSProfile
						require.NoError(t, domain.ValidateBPSProfileJSON(bad.Credential.BPSProfile))
					case "generation":
						bad.Credential.ResourceGeneration++
					}
					p, err := adapter.Prepare(t.Context(), bad)
					if p != nil {
						require.NoError(t, p.Close())
					}
					require.ErrorIs(t, err, sdkbridge.ErrBPSLoanMismatch, "first Prepare accepted a different %s", field)
					p, err = adapter.Prepare(t.Context(), original)
					require.NoError(t, err)
					require.Same(t, sel.Egress, p.Egress())
					require.NoError(t, p.Close())
					sel.Handle.Release()
					original.Loan = scheduler.BPSLoanFor(sel)
					require.NotNil(t, original.Loan)
					_, err = adapter.Prepare(t.Context(), original)
					require.ErrorIs(t, err, sdkbridge.ErrBPSLoanMismatch)
				})
			}
		}
	}
}
