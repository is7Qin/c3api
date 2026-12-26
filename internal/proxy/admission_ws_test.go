// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

const admissionWSFirst = `{"type":"response.create","model":"gpt-4o","input":"one","tags":[]}`

func newAdmissionWS(t *testing.T, n int) (*admissionFixture, *patchWSHooks) {
	t.Helper()
	hooks := &patchWSHooks{echo: true}
	up := newPatchWSUpstream(t, hooks)
	// Appending rather than setting catches both missed and doubled patches.
	tpl := wsPatchTpl(t, up.URL, `{"formats":{"openai-responses-ws":{"set":{"tags.-1":"patched"}}}}`)
	f := &admissionFixture{}
	for i := 1; i <= n; i++ {
		a := contAcc(int64(i), tpl, fmt.Sprintf("sk-%d", i), up.URL)
		a.MaxConcurrency = 1
		f.accounts = append(f.accounts, a)
	}
	f.Proxy = newPatchProxy(t, nil, map[int64][]*domain.Account{10: f.accounts}, nil, &f.logs, "", nil)
	f.cfg.ConcurrencyWaitTimeout, f.cfg.AffinityWaitTimeout = 10*time.Second, 5*time.Second
	f.cfg.FailoverAttempts = 1
	f.waiting = admission.New(8)
	f.SetAttemptLogs(&f.attempts)
	f.key("ck-1", 1)
	return f, hooks
}

func (f *admissionFixture) openWS(t *testing.T, first string) (*websocket.Conn, <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		f.HandleResponsesWS(w, r)
	}))
	t.Cleanup(gw.Close)
	c := dialPatchWS(t, gw, nil)
	t.Cleanup(func() {
		_ = c.CloseNow()
		f.StopAdmission()
		waitAdmissionWSDone(t, done)
	})
	require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(first)))
	return c, done
}

func waitAdmissionWSDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("WS handler still blocked after connection shutdown")
	}
}

func (f *admissionFixture) parkedWS(t *testing.T, hooks *patchWSHooks) int {
	t.Helper()
	require.Eventually(t, func() bool { return f.admission.account.Load() == 1 }, 2*time.Second, time.Millisecond)
	n, size := f.waiting.Depth()
	require.Equal(t, 1, n)
	require.Greater(t, size, len(admissionWSFirst), "charge backing capacity, not payload length")
	require.EqualValues(t, 1, f.Inflight())
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	require.Empty(t, hooks.snapshotHandshakes())
	return size
}

func (f *admissionFixture) wsRejection(t *testing.T, hooks *patchWSHooks, done <-chan struct{}, status int) {
	t.Helper()
	waitAdmissionWSDone(t, done)
	n, size := f.waiting.Depth()
	require.Zero(t, n)
	require.Zero(t, size)
	require.Zero(t, f.Inflight())
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	require.Empty(t, hooks.snapshotHandshakes())
	require.Empty(t, f.attempts.snapshot())
	require.Zero(t, f.rec.Pending())
	_, rows := drainSurface(t, f.Proxy, &captureLogStore{}, &f.logs)
	require.Len(t, rows, 1)
	require.Equal(t, status, rows[0].StatusCode)
}

func TestAdmissionWSNoNewAllocs(t *testing.T) {
	const format = domain.FormatOpenAIResponsesWS
	f, _ := newAdmissionWS(t, 1)
	publishAdmissionAffinity(f.Proxy, format, 1)
	c := dialPatchWS(t, newPatchWSUpstream(t, &patchWSHooks{}), nil)
	defer c.CloseNow()
	r := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	rm := &reqMeta{meta: projectKey(activeKey(1, 1, 10)), format: format, HasAffinity: true, AffinityHash: 42}
	base := testing.AllocsPerRun(500, func() {
		s, _, _, err := f.selectWithPlan(10, format, "gpt-4o", api.AttemptPlanIdentity{RequestID: "req-ws", UserID: 1}, scheduler.Execution{ApplyModelMapping: true, HasAffinity: true, AffinityHash: 42})
		if err != nil {
			panic(err)
		}
		s.Handle.Release()
	})
	got := testing.AllocsPerRun(500, func() {
		in := f.firstRoute(r.Context(), r, rm, "req-ws", "gpt-4o", 512)
		in.client, in.protocol = c, contProtocolWS
		d := f.admitFirst(&in)
		defer d.release()
		f.admitContinuation(&in, &d)
		if !f.promoteFirst(&in, &d) {
			panic("WS admission failed")
		}
	})
	require.Equal(t, base, got)
	require.Nil(t, rm.wait)
}

func TestAdmissionWSReaderDefersPayloadAndKeepsLimit(t *testing.T) {
	c := dialPatchWS(t, newPatchWSUpstream(t, &patchWSHooks{echo: true}), nil)
	c.SetReadLimit(16)
	rm := &reqMeta{wait: &admissionWait{}}
	defer rm.closeWS(c)
	r := &rm.wait.ws
	r.client = c
	peer := r.start(t.Context(), &Proxy{risk: newGatewayRisk(t, "enforce"), bill: riskHooks(t)})
	before := time.Now().UnixNano()
	require.NoError(t, c.Write(t.Context(), websocket.MessageText, []byte(admissionWSFirst)))
	waitAdmissionWSDone(t, r.done)
	require.GreaterOrEqual(t, r.started, before, "the message arrived only after the reader was parked")
	require.LessOrEqual(t, r.started, time.Now().UnixNano(), "publish the start before payload read or promotion")
	select {
	case <-peer:
		t.Fatal("oversized payload consumed during admission")
	default:
	}
	_, _, err := r.read()
	require.ErrorIs(t, err, websocket.ErrMessageTooBig, "only the relay should hit the message size limit")
}

// Split the second uncompressed message exactly after its masked header. A
// read for the payload proves the relay has already consumed the header.
type wsPayloadGate struct {
	net.Conn
	remaining       int
	reading, resume chan struct{}
}

func (c *wsPayloadGate) Read(buf []byte) (int, error) {
	if c.remaining > 0 {
		n, err := c.Conn.Read(buf[:min(len(buf), c.remaining)])
		c.remaining -= n
		return n, err
	}
	if c.remaining == 0 {
		c.remaining--
		close(c.reading)
		<-c.resume
	}
	return c.Conn.Read(buf)
}

type wsGatedUpgrade struct {
	http.ResponseWriter
	gate *wsPayloadGate
}

func (w wsGatedUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.(http.Hijacker).Hijack()
	w.gate.Conn = conn
	return w.gate, rw, err
}

func TestAdmissionWSFollowupHeaderPrecedesActivation(t *testing.T) {
	s, peers := newWSRoundSession(t, credential.TypeSIWC, 4)
	s.p.risk, s.p.bill = newGatewayRisk(t, "observe"), riskHooks(t)
	gate := &wsPayloadGate{remaining: 6 + len(riskWSCreate) + 6, reading: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan struct{})
	s.done = done
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		s.p.HandleResponsesWS(wsGatedUpgrade{w, gate}, r)
	}))
	t.Cleanup(gw.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, "ws"+gw.URL[4:]+"/v1/responses", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer ck-1"}}})
	require.NoError(t, err)
	s.client = client
	t.Cleanup(func() { _ = client.CloseNow() })
	t.Cleanup(func() {
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
	})
	require.NoError(t, client.Write(ctx, websocket.MessageText, []byte(riskWSCreate)))
	s.acceptFirst(t, peers)
	s.reply(t, riskFailed)
	require.NoError(t, client.Write(ctx, websocket.MessageText, []byte(riskWSCreate)))
	waitAdmissionWSDone(t, gate.reading)
	riskMode(t, s.p.risk, "enforce")
	riskReady(t, s.p.risk, "ws")
	close(gate.resume)
	readResponsesWSFrame(t, s.peer)
	s.reply(t, riskCompleted("b"))
	s.create(t)
	s.reply(t, riskCompleted("c"))
	rows, _ := s.finish(t, ResultSuccess)
	checkRiskSplit(t, roundRowOf(t, rows, 2), false)
	checkRiskSplit(t, roundRowOf(t, rows, 3), true)
}

func TestAdmissionWSQueuedFramesAndConnectionOwnership(t *testing.T) {
	f, hooks := newAdmissionWS(t, 1)
	holder, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
	c, done := f.openWS(t, admissionWSFirst)
	size := f.parkedWS(t, hooks)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	second := `{"type":"response.create","model":"gpt-4o","input":"two","tags":[]}`
	require.NoError(t, c.Write(ctx, websocket.MessageBinary, []byte(second)))

	// Make the wake transfer to a user gate while the second message is pending.
	m := activeKey(1, 1, 10)
	m.UserMaxConc, m.KeyMaxConc = 1, 1
	level, ok := f.auth.Acquire(m)
	require.True(t, ok)
	holder.Handle.Release()
	require.Eventually(t, func() bool { return f.admission.user.Load() == 1 }, 2*time.Second, time.Millisecond)
	n, b := f.waiting.Depth()
	require.Equal(t, 1, n)
	require.Equal(t, size, b)
	require.Empty(t, hooks.snapshotHandshakes())
	f.auth.Release(m, level)
	for _, want := range []websocket.MessageType{websocket.MessageText, websocket.MessageBinary} {
		typ, _, err := c.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, want, typ)
	}
	// A following control frame is an ordered barrier for duplicate delivery.
	control := `{"type":"response.cancel","response_id":"rsp_1"}`
	require.Equal(t, control, string(relayedFrame(t, c, []byte(control))))
	require.Equal(t, []string{
		`{"type":"response.create","model":"gpt-4o","input":"one","tags":["patched"]}`,
		`{"type":"response.create","model":"gpt-4o","input":"two","tags":["patched"]}`,
		control,
	}, hooks.snapshotFrames())
	require.Len(t, hooks.snapshotHandshakes(), 1)
	n, b = f.waiting.Depth()
	require.Zero(t, n)
	require.Zero(t, b)
	require.EqualValues(t, 1, f.admission.admitted.Load())
	require.EqualValues(t, 1, f.auth.InFlightUsers()[1])
	require.EqualValues(t, 1, f.auth.gate.store.Load().keys[1].Load())
	ri, _ := f.sched.Runtime(1)
	require.EqualValues(t, 1, ri.Concurrency)
	f.StopAdmission()
	f.CloseAllWS(ctx)
	require.NoError(t, ctx.Err(), "a promoted relay must not hold up shutdown")
	waitAdmissionWSDone(t, done)
	require.Zero(t, f.Inflight())
	require.Zero(t, f.auth.InFlightUsers()[1])
	require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
	ri, _ = f.sched.Runtime(1)
	require.Zero(t, ri.Concurrency)
}

func TestAdmissionWSIdleClose(t *testing.T) {
	f, hooks := newAdmissionWS(t, 1)
	f.hold(t, domain.FormatOpenAIResponsesWS)
	c, done := f.openWS(t, admissionWSFirst)
	f.parkedWS(t, hooks)
	_ = c.CloseNow()
	f.wsRejection(t, hooks, done, 499) // holder still owns the account
	require.EqualValues(t, 1, f.admission.cancelled.Load())
	require.Zero(t, f.admission.timeout.Load())
}

func TestAdmissionWSRejection(t *testing.T) {
	for _, how := range []string{"full", "timeout", "shutdown"} {
		t.Run(how, func(t *testing.T) {
			f, hooks := newAdmissionWS(t, 1)
			f.hold(t, domain.FormatOpenAIResponsesWS)
			var ticket *admission.Ticket
			switch how {
			case "full":
				ticket = f.waiting.Begin(1, 1, 1, 1, 0)
				require.NotNil(t, ticket)
				defer ticket.Close()
			case "timeout":
				f.cfg.ConcurrencyWaitTimeout = 50 * time.Millisecond
			}
			c, done := f.openWS(t, admissionWSFirst)
			status, msg := 429, "no available account"
			if how == "shutdown" {
				f.parkedWS(t, hooks)
				// With only hijacked sockets, HTTP shutdown may return immediately.
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				f.StopAdmission()
				f.CloseAllWS(ctx)
				require.NoError(t, ctx.Err())
				require.Zero(t, f.admission.cancelled.Load())
				status, msg = 503, "gateway shutting down"
			}
			require.JSONEq(t, `{"type":"error","error":{"message":"`+msg+`"}}`, string(readResponsesWSFrame(t, c)))
			if ticket != nil {
				ticket.Close()
				require.EqualValues(t, 1, f.admission.full.Load())
				require.Zero(t, f.admission.account.Load())
				// Never queued: keep the original graceful Close handshake.
				readResponsesWSClose(t, c, websocket.StatusNormalClosure)
			} else if how == "timeout" {
				require.EqualValues(t, 1, f.admission.timeout.Load())
			}
			// With a queued reader, don't help the gateway by closing or reading
			// again: it must close and join even when the peer stays idle.
			f.wsRejection(t, hooks, done, status)
		})
	}
}

func TestAdmissionWSShutdownBudget(t *testing.T) {
	f, hooks := newAdmissionWS(t, 1)
	holder, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
	c, done := f.openWS(t, admissionWSFirst)
	f.parkedWS(t, hooks)
	// Stall gate reacquisition after the ticket is detached. Even here the
	// handler still owns an admission reader, not an established relay.
	resuming := make(chan struct{})
	resume, release := context.WithCancel(t.Context())
	defer release()
	f.auth.gate.SetInstancesProvider(gateOnN(func() {
		close(resuming)
		<-resume.Done()
	}))
	holder.Handle.Release()
	waitAdmissionWSDone(t, resuming)
	budget, cancel := context.WithCancel(t.Context())
	cancel()
	f.StopAdmission()
	closed := make(chan struct{})
	go func() { f.CloseAllWS(budget); close(closed) }()
	waitAdmissionWSDone(t, closed)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	_, _, err := c.Read(ctx)
	require.NoError(t, ctx.Err())
	require.Error(t, err, "budget exhaustion must force-close even a stalled admission")
	release()
	f.wsRejection(t, hooks, done, 503)
	require.Zero(t, f.admission.cancelled.Load(), "our force-close is not a peer abort")
}

func TestAdmissionWSDialFailureClosesPendingReader(t *testing.T) {
	for _, tc := range []struct {
		lane, msg string
		dials     int
	}{
		{"static", "upstream rejected", 1},
		{"codex", "codex responses unavailable (adapter not wired)", 0},
		{"bps", "BPS responses unavailable (adapter not wired)", 0},
	} {
		t.Run(tc.lane, func(t *testing.T) {
			f, hooks := newAdmissionWS(t, 1)
			switch tc.lane {
			case "static":
				hooks.mu.Lock()
				hooks.rejectFirst, hooks.rejectCode = 1, http.StatusBadRequest
				hooks.mu.Unlock()
			case "codex":
				_, f.accounts[0] = preDeliveryCodexAccount(1)
			case "bps":
				_, f.accounts[0] = preDeliveryBPSAccount(1, &domain.AccountExt{AccountID: 1, CredentialType: credential.TypeBPS, BPSProfile: []byte(preDeliveryBPSProfileJSON)})
			}
			f.accounts[0].Template.SupportedFormats = []domain.RequestFormat{domain.FormatOpenAIResponsesWS}
			f.accounts[0].MaxConcurrency = 1
			f.reload(t)
			holder, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
			c, done := f.openWS(t, admissionWSFirst)
			f.parkedWS(t, hooks)
			if tc.lane != "static" {
				require.NoError(t, c.Write(t.Context(), websocket.MessageBinary, []byte(admissionWSFirst)))
			}
			holder.Handle.Release()
			require.JSONEq(t, `{"type":"error","error":{"message":"`+tc.msg+`"}}`, string(readResponsesWSFrame(t, c)))
			// Never acknowledge a close or send further input: neither an idle
			// reader nor a ready message may hold permits after failed dispatch.
			waitAdmissionWSDone(t, done)
			require.Len(t, hooks.snapshotHandshakes(), tc.dials)
			require.Len(t, f.attempts.snapshot(), tc.dials)
			require.EqualValues(t, 1, f.admission.admitted.Load())
			require.Zero(t, f.Inflight())
			require.Zero(t, f.auth.InFlightUsers()[1])
			require.Zero(t, f.auth.gate.store.Load().keys[1].Load())
			ri, _ := f.sched.Runtime(1)
			require.Zero(t, ri.Concurrency)
		})
	}
}

func TestAdmissionWSHardPin(t *testing.T) {
	for _, how := range []string{"wake", "stale", "timeout"} {
		t.Run(how, func(t *testing.T) {
			f, hooks := newAdmissionWS(t, 2)
			hooks.mu.Lock()
			hooks.frameLimit = 1 // flush the WS binding gate's pending echo on EOF
			hooks.mu.Unlock()
			target, a := f.hold(t, domain.FormatOpenAIResponsesWS)
			require.EqualValues(t, 1, target.AccountID)
			_, store, hook := contFixture(t)
			f.cont = store
			state, err := store.CreateOrRefresh(t.Context(), 1, 10, domain.RouteClassIDVal(pipelineID(a.RouteClassID)), contProtocolWS, "resp_prev", 1, parityFP(t, a.CandidateFingerprint), a.IdentityRevision)
			require.NoError(t, err)
			require.Equal(t, "created", state)
			hook.n.Store(0)
			if how == "timeout" {
				f.cfg.ConcurrencyWaitTimeout = 100 * time.Millisecond
			}
			c, done := f.openWS(t, `{"type":"response.create","model":"gpt-4o","input":"next","previous_response_id":"resp_prev"}`)
			if how != "timeout" {
				f.parkedWS(t, hooks)
				other, _ := f.sched.Runtime(2)
				require.Zero(t, other.Concurrency, "must drop the provisional lease")
				if how == "stale" {
					f.accounts[0].IdentityRevision++
					f.reload(t)
				}
				target.Handle.Release()
			}
			frame := string(readResponsesWSFrame(t, c))
			require.EqualValues(t, 1, hook.n.Load(), "resolve the WS binding once, not once per wake")
			switch how {
			case "wake":
				require.Contains(t, frame, `"type":"echo"`)
				h := hooks.snapshotHandshakes()
				require.Len(t, h, 1)
				require.Equal(t, "Bearer sk-1", h[0].Header.Get("Authorization"))
			case "stale":
				require.JSONEq(t, `{"type":"error","error":{"message":"previous response binding is stale"}}`, frame)
				f.wsRejection(t, hooks, done, 409)
			case "timeout":
				require.JSONEq(t, `{"type":"error","error":{"message":"no available account"}}`, frame)
				f.wsRejection(t, hooks, done, 429)
				require.EqualValues(t, 1, f.admission.timeout.Load())
			}
		})
	}
}

func TestAdmissionWSAffinity(t *testing.T) {
	for _, how := range []string{"hit", "spill"} {
		t.Run(how, func(t *testing.T) {
			f, hooks := newAdmissionWS(t, 2)
			publishAdmissionAffinity(f.Proxy, domain.FormatOpenAIResponsesWS, 1, 2)
			holder, _ := f.hold(t, domain.FormatOpenAIResponsesWS)
			if how == "spill" {
				f.cfg.AffinityWaitTimeout = 50 * time.Millisecond
			}
			c, _ := f.openWS(t, `{"type":"response.create","model":"gpt-4o","prompt_cache_key":"sticky"}`)
			if how == "hit" {
				f.parkedWS(t, hooks)
				holder.Handle.Release()
			}
			require.Contains(t, string(readResponsesWSFrame(t, c)), `"type":"echo"`)
			h := hooks.snapshotHandshakes()
			require.Len(t, h, 1)
			if how == "hit" {
				require.Equal(t, "Bearer sk-1", h[0].Header.Get("Authorization"))
				require.EqualValues(t, 1, f.admission.affinityHit.Load())
			} else {
				require.Equal(t, "Bearer sk-2", h[0].Header.Get("Authorization"))
				require.EqualValues(t, 1, f.admission.affinitySpill.Load())
			}
		})
	}
}
