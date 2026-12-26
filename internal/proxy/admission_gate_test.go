// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/testsupport/racetest"
	"github.com/is7qin/c3api/internal/usage"
)

func admissionGateProxy(tb testing.TB, user, key int) *Proxy {
	tb.Helper()
	m := activeKey(1, 1, 10)
	m.UserMaxConc, m.KeyMaxConc = user, key
	a := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": m}}, noopUserLoader{users: map[int64]domain.UserSnapshot{}}, nil, nil, true)
	require.NoError(tb, a.Reload(tb.Context()))
	cfg := Config{MaxBodySize: 1 << 20, ConcurrencyWaitTimeout: 2 * time.Second, MaxWaiting: 8, BillingCapture: true}
	return New(cfg, nil, nil, nil, a, nil, nil, nil, Deps{})
}

func admissionGateKey(t *testing.T, p *Proxy) domain.KeyMeta {
	t.Helper()
	m, ok := p.auth.Authenticate(chatReq("ck-1"))
	require.True(t, ok)
	return m
}

func holdAdmissionGate(t *testing.T, p *Proxy, raw string) (context.Context, *http.Request, *reqMeta) {
	t.Helper()
	w := httptest.NewRecorder()
	r := chatReq(raw)
	ctx, rm, _, ok := p.guardPipeline(w, r, domain.FormatOpenAIChat, "r", time.Now(), true)
	require.True(t, ok, w.Body.String())
	t.Cleanup(func() { rm.releaseGate(); p.inflight.Add(-1) })
	return ctx, r, rm
}

func requireGateDepth(t *testing.T, p *Proxy, waiters, size int) {
	t.Helper()
	synctest.Wait()
	n, b := p.waiting.Depth()
	require.Equal(t, waiters, n)
	require.Equal(t, size, b)
}

func TestAdmissionOwnerNoRequestCopy(t *testing.T) {
	p := admissionGateProxy(t, 10, 10)
	transport, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, r := httptest.NewRecorder(), chatReq("ck-1").WithContext(transport)
	var ctx context.Context
	var rm *reqMeta
	allocs := testing.AllocsPerRun(1000, func() {
		var ok bool
		ctx, rm, _, ok = p.guardPipeline(w, r, domain.FormatOpenAIChat, "r", time.Now(), true)
		if !ok {
			t.Fatal("guardPipeline rejected uncontended request")
		}
		rm.releaseGate()
		p.inflight.Add(-1)
	})
	require.Same(t, transport, r.Context())
	require.Nil(t, r.Context().Value(ctxKeyReqMeta{}))
	require.Same(t, rm, ctx.Value(ctxKeyReqMeta{}))
	require.NoError(t, ctx.Err())
	cancel()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Zero(t, p.Inflight())
	require.Zero(t, p.auth.InFlightUsers()[1])
	require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
	// On amd64 the 368 B guard budget includes a 48 B context binding.
	require.LessOrEqual(t, unsafe.Sizeof(reqMeta{}), uintptr(320))
	if !racetest.Enabled {
		// One reqMeta and its context binding, no request copy or second binding.
		require.LessOrEqual(t, allocs, float64(2))
	}
}

func TestAdmissionGateWaitBeforeBody(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		user, key int
	}{
		{"user across keys", "ck-2", 1, 1},
		{"key rolls user back", "ck-1", 2, 1},
		{"unlimited user still counted", "ck-1", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := admissionGateProxy(t, tc.user, tc.key)
				_, _, first := holdAdmissionGate(t, p, "ck-1")
				second := admissionGateKey(t, p)
				second.KeyID = 2
				p.auth.Upsert("ck-2", second)
				p.auth.Upsert("other", activeKey(3, 2, 10))
				body := bytes.NewBufferString("!")
				r, w := chatReq(tc.raw), httptest.NewRecorder()
				r.Body = io.NopCloser(body)
				go p.HandleChat(w, r)
				requireGateDepth(t, p, 1, 0)
				require.Equal(t, 1, body.Len(), "body read before admission")
				require.Equal(t, int64(2), p.Inflight())
				require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
				third := chatOnce(p, tc.raw)
				require.Equal(t, 429, third.Code)
				require.Contains(t, third.Body.String(), "concurrency limit exceeded")
				require.Equal(t, "1", third.Header().Get("Retry-After"))
				require.Equal(t, int64(1), p.admission.full.Load())
				_, _, other := holdAdmissionGate(t, p, "other")
				other.releaseGate()
				requireGateDepth(t, p, 1, 0)
				require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
				require.NoError(t, p.auth.Reload(t.Context()))
				first.releaseGate()
				requireGateDepth(t, p, 0, 0)
				require.Equal(t, 400, w.Code, "invalid JSON should only be read after the slot is available")
				require.Zero(t, body.Len())
				require.Zero(t, p.auth.InFlightUsers()[1])
				require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
				require.Equal(t, int64(1), p.admission.admitted.Load())
				if tc.user == 1 {
					require.Equal(t, int64(1), p.admission.user.Load())
				} else {
					require.Equal(t, int64(1), p.admission.key.Load())
				}
			})
		})
	}
}

func TestAdmissionGateUnlimitedAndDisabled(t *testing.T) {
	p := admissionGateProxy(t, 0, 0)
	for range 12 {
		holdAdmissionGate(t, p, "ck-1")
	}
	require.Equal(t, int64(12), p.auth.InFlightUsers()[1])
	require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
	for _, cfg := range []Config{{MaxWaiting: 1}, {ConcurrencyWaitTimeout: time.Second}} {
		g := New(cfg, nil, nil, nil, p.auth, nil, nil, nil, Deps{})
		m := activeKey(4, 4, 10)
		m.UserMaxConc = 1
		g.auth.Upsert("ck-4", m)
		_, _, first := holdAdmissionGate(t, g, "ck-4")
		w := chatOnce(g, "ck-4")
		require.Equal(t, 429, w.Code)
		require.Empty(t, w.Header().Get("Retry-After"))
		require.Nil(t, g.waiting)
		g.StopAdmission()
		first.releaseGate()
	}
}

func TestAdmissionGateAbort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		kind   domain.ErrorType
	}{
		{"timeout", 429, domain.Err429}, {"cancel", 499, domain.ErrAbort}, {"stop", 503, domain.Err5xx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := admissionGateProxy(t, 1, 1)
				_, _, first := holdAdmissionGate(t, p, "ck-1")
				us, es, attempts := &captureLogStore{}, &captureLogStore{}, &captureAttemptSink{}
				p.cfg.UsageCapture = true
				p.rec = usage.New(usage.UsageConfig{BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour}, us, nil)
				p.errlog = usage.NewErrLogWorker(usage.ErrLogConfig{QueueSize: 100, FlushInterval: time.Hour}, es, nil)
				p.SetAttemptLogs(attempts)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := httptest.NewRecorder()
				done := make(chan struct{})
				go func() { p.HandleChat(w, chatReq("ck-1").WithContext(ctx)); close(done) }()
				requireGateDepth(t, p, 1, 0)
				switch tc.name {
				case "stop":
					p.StopAdmission()
					p.StopAdmission()
					first.releaseGate()
				case "cancel":
					cancel()
					first.releaseGate()
				}
				<-done
				requireGateDepth(t, p, 0, 0)
				require.Equal(t, int64(1), p.Inflight())
				if tc.status == 499 {
					require.Empty(t, w.Body.String())
					require.Equal(t, int64(1), p.admission.cancelled.Load())
				} else {
					require.Equal(t, tc.status, w.Code)
				}
				if tc.status == 429 {
					require.Equal(t, "1", w.Header().Get("Retry-After"))
					require.Equal(t, int64(1), p.admission.timeout.Load())
					require.Equal(t, (2 * time.Second).Microseconds(), p.admission.durationUS.Load())
				}
				usageRows, errRows := drainSurface(t, p, us, es)
				require.Empty(t, usageRows)
				require.Empty(t, attempts.snapshot())
				require.Len(t, errRows, 1)
				require.Equal(t, tc.status, errRows[0].StatusCode)
				require.Equal(t, tc.kind, errRows[0].ErrorType)
				require.Equal(t, int64(1), errRows[0].KeyID)
			})
		})
	}
}

func TestAdmissionGateRevalidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"revoke", 401}, {"rotate", 401}, {"user disabled", 401}, {"changed group", 403}, {"lost entitlement", 403}, {"quota", 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := admissionGateProxy(t, 0, 1)
				m := activeKey(1, 1, 10)
				m.KeyMaxConc = 1
				m.HasQuota = true
				m.Quota = 10
				p.auth.Upsert("ck-1", m)
				reader := &fakeQuotaReader{}
				p.auth.gate.setReclaimer(reader)
				_, _, first := holdAdmissionGate(t, p, "ck-1")
				w := httptest.NewRecorder()
				go p.HandleChat(w, chatReq("ck-1"))
				requireGateDepth(t, p, 1, 0)
				switch tc.name {
				case "revoke":
					p.auth.Delete("ck-1")
				case "rotate":
					p.auth.Delete("ck-1")
					p.auth.Upsert("ck-new", m)
					require.Equal(t, 429, chatOnce(p, "ck-new").Code, "old in-flight and wait positions must survive rotation")
				case "user disabled":
					p.auth.UpsertUser(1, domain.UserSnapshot{Status: domain.UserStatusDisabled})
				case "changed group":
					m.GroupID++
					p.auth.Upsert("ck-1", m)
				case "lost entitlement":
					m.GroupEntitled = false
					p.auth.Upsert("ck-1", m)
				case "quota":
					p.auth.DeductQuota(1, 10)
				}
				first.releaseGate()
				requireGateDepth(t, p, 0, 0)
				require.Equal(t, tc.status, w.Code, w.Body.String())
				require.Zero(t, p.auth.InFlightUsers()[1])
				require.Zero(t, reader.callCount(), "wake must not reclaim quota")
				if tc.name == "quota" {
					require.Contains(t, w.Body.String(), "key quota exhausted")
				}
				if tc.name == "rotate" {
					holdAdmissionGate(t, p, "ck-new")
				}
			})
		})
	}
}

// 初鉴与抢占之间可能发生 rotation；旧 raw 即使拿到原计数器也不能执行。
func TestAdmissionGateRotationDuringQuotaReclaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 0, 1)
		m := activeKey(1, 1, 10)
		m.KeyMaxConc = 1
		m.HasQuota = true
		m.Quota = 10
		p.auth.SetInstancesProvider(fakeInstances(2))
		p.auth.Upsert("ck-1", m)
		reader := &fakeQuotaReader{blockCh: make(chan struct{})}
		p.auth.gate.setReclaimer(reader)
		p.auth.DeductQuota(1, 5)
		w := httptest.NewRecorder()
		go p.guardPipeline(w, chatReq("ck-1"), domain.FormatOpenAIChat, "r", time.Now(), true)
		synctest.Wait()
		require.Equal(t, 1, reader.callCount())
		p.auth.Delete("ck-1")
		p.auth.Upsert("ck-new", m)
		close(reader.blockCh)
		requireGateDepth(t, p, 0, 0)
		require.Equal(t, 401, w.Code)
		require.Zero(t, p.auth.InFlightUsers()[1])
		require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
	})
}

func TestAdmissionGateReleaseGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 1, 1)
		_, _, first := holdAdmissionGate(t, p, "ck-1")
		rm := &reqMeta{meta: first.meta}
		snap := p.auth.gate.store.Load()
		_, blocked := p.auth.gate.take(snap, &rm.meta, true)
		require.NotNil(t, blocked.counter)
		first.releaseGate() // after the failed acquire, before subscribing
		require.Nil(t, p.waitGate(t.Context(), chatReq("ck-1"), rm, nil, 0, nil, snap, blocked))
		defer rm.releaseGate()
		requireGateDepth(t, p, 0, 0)
		require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
		require.Zero(t, p.admission.user.Load(), "immediate recheck is not a wait")
	})
}

type gateOnN func()

func (f gateOnN) ClusterInstances() int { f(); return 1 }

func TestAdmissionGatePanicDuringReacquire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 0, 1)
		_, _, first := holdAdmissionGate(t, p, "ck-1")
		panicked := make(chan any, 1)
		go func() {
			defer func() { panicked <- recover() }()
			p.HandleChat(httptest.NewRecorder(), chatReq("ck-1"))
		}()
		requireGateDepth(t, p, 1, 0)
		p.auth.gate.SetInstancesProvider(gateOnN(func() { panic("share") }))
		first.releaseGate()
		require.Equal(t, "share", <-panicked)
		requireGateDepth(t, p, 0, 0)
		require.Zero(t, p.auth.InFlightUsers()[1], "partial user acquisition leaked on panic")
		require.Equal(t, int64(1), p.Inflight(), "only the original guard is still owned")
	})
}

func TestAdmissionGatePublicationDuringResume(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		p := admissionGateProxy(t, 1, 1)
		ctx, r, rm := holdAdmissionGate(t, p, "ck-1")
		m := admissionGateKey(t, p)
		rm.releaseGate()
		p.auth.gate.SetInstancesProvider(gateOnN(func() {
			p.auth.gate.SetInstancesProvider(nil)
			if rotate {
				p.auth.Delete("ck-1")
				p.auth.Upsert("new", m)
			} else {
				require.NoError(t, p.auth.Reload(t.Context()))
			}
		}))
		e := p.resumeGate(ctx, r, rm, "m", 1, nil, false)
		if rotate {
			require.Same(t, errInvalidKey, e, "the old raw is revoked even if the ID is reused")
			require.Zero(t, p.auth.InFlightUsers()[1])
		} else {
			require.Nil(t, e, "equivalent reload is not a policy change")
			require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
		}
	}
}

func TestAdmissionGateLegacyLateAcquire(t *testing.T) {
	p := admissionGateProxy(t, 1, 1)
	m, _ := p.auth.Authenticate(chatReq("ck-1"))
	p.auth.gate.SetInstancesProvider(gateOnN(func() {
		p.auth.gate.SetInstancesProvider(nil)
		p.auth.Delete("ck-1")
		p.auth.Upsert("ck-new", m)
	}))
	if level, ok := p.auth.Acquire(m); ok {
		p.auth.Release(m, level)
	}
	require.Zero(t, p.auth.gate.store.Load().keys[1].Load(), "late legacy release decremented the replacement counter")
	require.Zero(t, p.auth.InFlightUsers()[1])
}

func TestAdmissionGateTransferAccountGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 1, 1)
		ctx, r, rm := holdAdmissionGate(t, p, "ck-1")
		w := p.startWait(rm)
		defer w.finish()
		target := admission.Target{Signal: &admission.Signal{}, ID: 7, Limit: 4}
		w.begin(rm, 42).Watch(target)
		out := make(chan *formatError, 1)
		go func() {
			_, e := w.park(ctx, rm, nil, time.Time{}, errTooMany, &p.admission.account)
			if e == nil {
				e = p.resumeGate(ctx, r, rm, "m", 42, nil, false)
			}
			out <- e
		}()
		requireGateDepth(t, p, 1, 42)
		require.Zero(t, p.auth.InFlightUsers()[1])
		require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
		_, _, other := holdAdmissionGate(t, p, "ck-1")
		next := p.waiting.Begin(3, 3, 1, 1, 0)
		next.Watch(target)
		<-time.After(750 * time.Millisecond)
		target.Signal.Released()
		requireGateDepth(t, p, 2, 42)
		select {
		case <-next.Ready():
		default:
			t.Fatal("blocked gate retained unused account grant")
		}
		require.Same(t, target.Signal, next.Close().Signal)
		target.Signal.Notify()
		requireGateDepth(t, p, 1, 42)
		require.Equal(t, int64(1), p.admission.user.Load())
		other.releaseGate()
		require.Nil(t, <-out)
		requireGateDepth(t, p, 0, 0)
		require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
		require.Zero(t, p.admission.admitted.Load(), "gate transfer is not final promotion")
	})
}

func TestAdmissionGateGraceAtTotal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 1, 1)
		ctx, r, rm := holdAdmissionGate(t, p, "ck-1")
		w := p.startWait(rm)
		defer w.finish()
		w.begin(rm, 64).Watch(admission.Target{Signal: &admission.Signal{}, ID: 7, Limit: 1})
		spill, e := w.park(ctx, rm, nil, time.Now().Add(3*time.Second), errTooMany, &p.admission.account)
		require.True(t, spill)
		require.Nil(t, e)
		require.Zero(t, p.admission.timeout.Load())
		requireGateDepth(t, p, 0, 0)
		require.Nil(t, p.resumeGate(ctx, r, rm, "m", 64, nil, false), "one immediate normal scan remains possible")
		_, e = w.check(ctx, nil, time.Time{}, errTooMany)
		require.Same(t, errTooMany, e, "no general wait budget remains")
	})
}

func TestAdmissionGateRollbackSignal(t *testing.T) {
	p := admissionGateProxy(t, 2, 1)
	holdAdmissionGate(t, p, "ck-1")
	s := p.auth.gate.store.Load()
	user := p.waiting.Begin(2, 2, 1, 1, 0)
	user.Watch(admission.Target{Signal: &s.users[1].availability})
	key := p.waiting.Begin(3, 3, 1, 1, 0)
	defer key.Close()
	key.Watch(admission.Target{Signal: &s.keys[1].availability})
	_, ok := p.auth.Acquire(admissionGateKey(t, p))
	require.False(t, ok)
	select {
	case <-user.Ready():
	default:
		t.Fatal("partial user rollback stranded another key")
	}
	select {
	case <-key.Ready():
		t.Fatal("failed key probe advertised a nonexistent permit")
	default:
	}
	user.Close().Signal.Notify()
}

func TestAdmissionGateRollbackWakeHandoff(t *testing.T) { testAdmissionGateWakeHandoff(t, 1) }
func TestAdmissionGateHeldWakeHandoff(t *testing.T)     { testAdmissionGateWakeHandoff(t, 2) }

func testAdmissionGateWakeHandoff(t *testing.T, keyLimit int) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 5, keyLimit)
		defer p.StopAdmission()
		_, _, holder := holdAdmissionGate(t, p, "ck-1") // one key slot already taken
		m := admissionGateKey(t, p)
		m.KeyID, m.UserMaxConc = 2, 4
		p.auth.Upsert("ck-2", m)
		m.KeyID, m.UserMaxConc = 3, 5
		p.auth.Upsert("ck-3", m)
		m.KeyID, m.KeyMaxConc = 4, 0
		p.auth.Upsert("other", m)
		_, _, x := holdAdmissionGate(t, p, "other")
		_, _, y := holdAdmissionGate(t, p, "other")
		for range 2 {
			holdAdmissionGate(t, p, "other")
		}

		// Pause A at the return from take. B and C run the real gate loop
		// before A handles its result, with no intervening publication.
		g := p.auth.gate
		snap := g.store.Load()
		rm := &reqMeta{meta: holder.meta}
		_, blocked := g.take(snap, &rm.meta, true)
		require.Same(t, snap.users[1], blocked.counter)
		a := p.startWait(rm)
		defer a.finish()
		a.begin(rm, 0).Watch(admission.Target{Signal: &blocked.counter.availability})
		require.False(t, blocked.available(g, blocked.counter.Load(), g.instancesN()))
		go p.HandleChat(httptest.NewRecorder(), chatReq("ck-2"))
		requireGateDepth(t, p, 2, 0)
		var promoted *reqMeta
		go func() {
			_, promoted, _, _ = p.guardPipeline(httptest.NewRecorder(), chatReq("ck-3"), domain.FormatOpenAIChat, "c", time.Now(), true)
		}()
		requireGateDepth(t, p, 3, 0)
		x.releaseGate()
		a.closeTicket()
		require.Same(t, &blocked.counter.availability, a.grant)
		rm.held, blocked = g.takeWithWait(snap, &rm.meta, true, a)
		t.Cleanup(rm.releaseGate)
		if keyLimit == 1 {
			require.Same(t, snap.keys[1], blocked.counter)
			require.Nil(t, a.grant, "A cannot settle or pass the rollback a second time")
		} else {
			require.Nil(t, blocked.counter)
			require.Same(t, snap.keys[1], rm.held.key)
			require.EqualValues(t, 5, p.auth.InFlightUsers()[1])
			y.releaseGate() // an independent opportunity while A holds both permits
		}
		synctest.Wait()
		require.NotNil(t, promoted, "B cannot use seat 5; C must get it without waiting for A's post-take cleanup")
		defer promoted.releaseGate()
		defer p.inflight.Add(-1)
		a.settle()
		require.EqualValues(t, 5, p.auth.InFlightUsers()[1])
		requireGateDepth(t, p, 1, 0)
	})
}

func TestAdmissionGatePassUnusedWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 3, 0)
		_, _, first := holdAdmissionGate(t, p, "ck-1")
		holdAdmissionGate(t, p, "ck-1")
		holdAdmissionGate(t, p, "ck-1")
		m := admissionGateKey(t, p)
		m.KeyID = 2
		p.auth.Upsert("ck-2", m)
		w1, w2 := httptest.NewRecorder(), httptest.NewRecorder()
		go p.HandleChat(w1, chatReq("ck-2"))
		requireGateDepth(t, p, 1, 0)
		r := chatReq("ck-1")
		r.Body = io.NopCloser(bytes.NewBufferString("!"))
		go p.HandleChat(w2, r)
		requireGateDepth(t, p, 2, 0)
		p.auth.Delete("ck-2")
		first.releaseGate()
		requireGateDepth(t, p, 0, 0)
		require.Equal(t, 401, w1.Code)
		require.Equal(t, 400, w2.Code, "valid waiter must receive the unused grant")
		require.Equal(t, int64(2), p.auth.InFlightUsers()[1])
	})
}

// 同一用户等待者的钱包判定按请求冻结。第一个等待者较紧，不能消耗第二位能用的唤醒。
func TestAdmissionGateClampedWakeHandoff(t *testing.T) {
	for _, tc := range []struct{ limit, clamp, whileQueued int }{{3, 1, 3}, {5, 3, 5}, {5, 3, 3}} {
		synctest.Test(t, func(t *testing.T) {
			p := admissionGateProxy(t, tc.limit, 0)
			defer p.StopAdmission()
			initial := admissionGateKey(t, p)
			p.cfg.LowBalanceConcCap, p.cfg.LowBalanceConcThresholdMilli = tc.clamp, 10
			bal := reloadBalances(t, map[int64]int64{1: 100})
			p.bill = &BillingHooks{Balances: bal}
			_, _, first := holdAdmissionGate(t, p, "ck-1")
			for i := 1; i < tc.limit; i++ {
				holdAdmissionGate(t, p, "ck-1")
			}
			bal.Set(1, 1)
			go p.HandleChat(httptest.NewRecorder(), chatReq("ck-1"))
			requireGateDepth(t, p, 1, 0)
			bal.Set(1, 100)
			if tc.whileQueued != tc.limit {
				m := initial
				m.UserMaxConc = tc.whileQueued
				p.auth.Upsert("ck-1", m)
			}
			var promoted *reqMeta
			go func() {
				_, promoted, _, _ = p.guardPipeline(httptest.NewRecorder(), chatReq("ck-1"), domain.FormatOpenAIChat, "b", time.Now(), true)
			}()
			requireGateDepth(t, p, 2, 0)
			if tc.whileQueued != tc.limit {
				p.auth.Upsert("ck-1", initial)
			}
			first.releaseGate()
			synctest.Wait()
			require.NotNil(t, promoted, "a single release must reach the less restricted waiter (clamp %d, registration cap %d)", tc.clamp, tc.whileQueued)
			defer p.inflight.Add(-1)
			defer promoted.releaseGate()
			require.Equal(t, int64(tc.limit), p.auth.InFlightUsers()[1])
			require.Equal(t, int64(1), p.admission.admitted.Load())
		})
	}
}

func TestAdmissionGateDifferentLimitWakeHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 5, 0)
		defer p.StopAdmission()
		_, _, first := holdAdmissionGate(t, p, "ck-1")
		for range 4 {
			holdAdmissionGate(t, p, "ck-1")
		}
		m := admissionGateKey(t, p)
		m.KeyID, m.UserMaxConc = 2, 4
		p.auth.Upsert("ck-2", m)
		go p.HandleChat(httptest.NewRecorder(), chatReq("ck-2"))
		requireGateDepth(t, p, 1, 0)
		var promoted *reqMeta
		go func() {
			_, promoted, _, _ = p.guardPipeline(httptest.NewRecorder(), chatReq("ck-1"), domain.FormatOpenAIChat, "b", time.Now(), true)
		}()
		requireGateDepth(t, p, 2, 0)
		first.releaseGate()
		synctest.Wait()
		require.NotNil(t, promoted, "L=4: only the C=5 sibling can use this release")
		defer p.inflight.Add(-1)
		defer promoted.releaseGate()
		requireGateDepth(t, p, 1, 0)
		require.EqualValues(t, 1, p.admission.admitted.Load())
		require.Zero(t, p.admission.full.Load())
		require.LessOrEqual(t, p.admission.user.Load(), int64(3), "at most one retry for the C=4 head")
	})
}

func TestAdmissionGateGeminiPolicyAfterBody(t *testing.T) {
	for _, action := range []string{"countTokens", "generateContent"} {
		t.Run(action, func(t *testing.T) {
			p := admissionGateProxy(t, 1, 1)
			m := activeKey(1, 1, 10)
			m.UserMaxConc, m.KeyMaxConc = 1, 1
			m.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertGeminiToChat}
			p.auth.Upsert("ck-1", m)
			r := chatReq("ck-1")
			ctx, rm, _, ok := p.guardPipeline(httptest.NewRecorder(), r, domain.FormatGemini, "g", time.Now(), true)
			require.True(t, ok)
			defer p.inflight.Add(-1)
			defer rm.releaseGate()
			rm.releaseGate()
			m.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertGeminiToResp}
			p.auth.Upsert("ck-1", m)
			e := p.resumeGate(ctx, r, rm, "m", 32, nil, action == "countTokens")
			if action != "countTokens" {
				require.Same(t, errAdmissionChanged, e)
				return
			}
			require.Nil(t, e, "native-only countTokens does not use a conversion direction")
			require.Equal(t, int64(1), p.auth.gate.store.Load().keys[1].Load())
			rm.releaseGate()
			m.GroupEntitled = false
			p.auth.Upsert("ck-1", m)
			require.Same(t, errGroupNotEntitled, p.resumeGate(ctx, r, rm, "m", 32, nil, action == "countTokens"))
			require.Zero(t, p.auth.InFlightUsers()[1])
		})
	}
}

func TestAdmissionGateFreezeAndRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 0, 0)
		p.cfg.LowBalanceConcCap = 1
		p.cfg.LowBalanceConcThresholdMilli = 10
		loader := &fakeBalanceLoader{m: map[int64]int64{1: 0}, gm: map[int64]int{10: 0}}
		bal := billing.NewBalances(loader, nil)
		require.NoError(t, bal.Reload(t.Context()))
		p.bill = &BillingHooks{Balances: bal}
		_, _, first := holdAdmissionGate(t, p, "ck-1")
		var rm *reqMeta
		go func() {
			_, rm, _, _ = p.guardPipeline(httptest.NewRecorder(), chatReq("ck-1"), domain.FormatOpenAIChat, "r", time.Now(), true)
		}()
		requireGateDepth(t, p, 1, 0)
		loader.gm[10] = 10000
		loader.m[1] = 100
		require.NoError(t, bal.Reload(t.Context()))
		m := activeKey(1, 1, 10)
		m.UserMaxConc, m.KeyMaxConc = 4, 2
		m.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
		m.ServiceTierForce = domain.ServiceTierForce{"priority": {"m"}}.Compile()
		p.auth.Upsert("ck-1", m)
		first.releaseGate()
		requireGateDepth(t, p, 0, 0)
		require.NotNil(t, rm)
		defer rm.releaseGate()
		defer p.inflight.Add(-1)
		require.True(t, rm.freeOnly, "must not decide payer and multiplier again")
		require.Equal(t, 1, rm.meta.UserMaxConc, "low-balance decision is frozen")
		require.Equal(t, 2, rm.meta.KeyMaxConc)
		require.EqualValues(t, 1, p.auth.gate.store.Load().keys[1].Load(), "wake acquired the newly limited key")
		require.Equal(t, m.ProtocolConverts, rm.meta.ProtocolConverts, "before body parsing use current policy")
		require.Same(t, m.ServiceTierForce, rm.meta.ServiceTierForce)
	})
}

func TestAdmissionGateAfterBody(t *testing.T) {
	for _, peerClose := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			p := admissionGateProxy(t, 1, 1)
			_, _, first := holdAdmissionGate(t, p, "ck-1")
			r := chatReq("ck-1")
			var ctx context.Context
			var rm *reqMeta
			go func() {
				ctx, rm, _, _ = p.guardPipeline(httptest.NewRecorder(), r, domain.FormatOpenAIChat, "r", time.Now(), true)
			}()
			requireGateDepth(t, p, 1, 0)
			<-time.After(750 * time.Millisecond) // synctest 虚拟时间，前半段已花 750ms。
			first.releaseGate()
			requireGateDepth(t, p, 0, 0)
			require.NotNil(t, rm)
			defer p.inflight.Add(-1)
			defer rm.releaseGate()
			<-time.After(5 * time.Second) // 模拟成功准入后的读体，不得耗掉剩余预算。
			require.NoError(t, ctx.Err())
			rm.releaseGate()
			rm.releaseGate()
			holdAdmissionGate(t, p, "ck-1")
			peer := make(chan struct{})
			out := make(chan *formatError, 1)
			start := time.Now()
			go func() { out <- p.resumeGate(ctx, r, rm, "gpt-4o", 1024, peer, false) }()
			requireGateDepth(t, p, 1, 1024)
			if peerClose {
				close(peer)
				require.Equal(t, 499, (<-out).status)
			} else {
				require.Same(t, errConcurrency, <-out)
				require.Equal(t, 1250*time.Millisecond, time.Since(start), "gate reentry must share the remaining budget")
			}
			requireGateDepth(t, p, 0, 0)
			require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
		})
	}
}

func TestAdmissionGatePolicyAfterBody(t *testing.T) {
	for _, tc := range []string{"equivalent", "conversion changed", "force changed", "strip changed"} {
		t.Run(tc, func(t *testing.T) {
			p := admissionGateProxy(t, 1, 1)
			m := activeKey(1, 1, 10)
			m.UserMaxConc = 1
			m.KeyMaxConc = 1
			m.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertChatToResp}
			m.ServiceTierForce = domain.ServiceTierForce{"priority": {"m"}}.Compile()
			if tc == "strip changed" {
				m.ServiceTierForce = nil
			}
			p.auth.Upsert("ck-1", m)
			policy := billing.TierPolicyStrip
			p.bill = &BillingHooks{Balances: reloadBalances(t, map[int64]int64{1: 10}), TierPolicy: func(billing.Tier) billing.TierPolicyMode { return policy }}
			ctx, r, rm := holdAdmissionGate(t, p, "ck-1")
			r.Body = io.NopCloser(bytes.NewBufferString(`{"model":"m","service_tier":"flex"}`))
			model, _, body, _, ok := p.readAndParseFormatBody(ctx, domain.FormatOpenAIChat, formatParams{}, httptest.NewRecorder(), r, rm, "r", 10, time.Now())
			require.True(t, ok)
			rm.releaseGate()
			switch tc {
			case "equivalent":
				m.ProtocolConverts = []domain.ProtocolConvert{domain.ProtocolConvertMessToChat, domain.ProtocolConvertChatToResp}
				m.ServiceTierForce = domain.ServiceTierForce{"priority": {"m", "other"}}.Compile()
			case "conversion changed":
				m.ProtocolConverts = nil
			case "force changed":
				m.ServiceTierForce = domain.ServiceTierForce{"flex": {"m"}}.Compile()
			case "strip changed":
				policy = billing.TierPolicyPassthrough
			}
			p.auth.Upsert("ck-1", m)
			err := p.resumeGate(ctx, r, rm, model, cap(body), nil, false)
			if tc == "equivalent" {
				require.Nil(t, err)
				require.Equal(t, int64(1), p.auth.InFlightUsers()[1])
				return
			}
			require.NotNil(t, err)
			require.Equal(t, 503, err.status)
			require.Zero(t, p.auth.InFlightUsers()[1])
		})
	}
}

type admissionPanicBody struct{}

func (admissionPanicBody) Read([]byte) (int, error) { panic("read") }

func TestAdmissionGatePanicSafeRelease(t *testing.T) {
	p := admissionGateProxy(t, 1, 1)
	r := chatReq("ck-1")
	r.Body = io.NopCloser(admissionPanicBody{})
	require.PanicsWithValue(t, "read", func() { p.HandleChat(httptest.NewRecorder(), r) })
	require.Zero(t, p.Inflight())
	require.Zero(t, p.auth.InFlightUsers()[1])
	require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
}

// Delete + Upsert 同一 KeyID 不能让旧在途请求与新密钥各占一个 C=1。
func TestAdmissionGateRotateOccupied(t *testing.T) {
	p := guardProxy(t, 0, 0, 0, false, false, nil)
	m := activeKey(1, 1, 10)
	m.KeyMaxConc = 1
	p.auth.Upsert("ck-1", m)
	_, _, level, ok := p.guardPipeline(httptest.NewRecorder(), chatReq("ck-1"), domain.FormatOpenAIChat, "r", time.Now(), true)
	require.True(t, ok)
	p.auth.Delete("ck-1")
	require.NoError(t, p.auth.Reload(t.Context()))
	p.auth.Upsert("ck-new", m)
	w := httptest.NewRecorder()
	_, _, _, ok = p.guardPipeline(w, chatReq("ck-new"), domain.FormatOpenAIChat, "n", time.Now(), true)
	require.False(t, ok, "rotation bypassed an occupied key counter")
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	p.auth.Release(m, level)
	require.Zero(t, p.auth.InFlightUsers()[1])
	require.Zero(t, p.auth.gate.store.Load().keys[1].Load())
	p.auth.Delete("ck-new")
	require.NoError(t, p.auth.Reload(t.Context()))
	require.Empty(t, p.auth.InFlightUsers())
	require.Empty(t, p.auth.gate.store.Load().keys)
}

func TestAdmissionGateMissingCounterStopsForwarding(t *testing.T) {
	p := guardProxy(t, 0, 0, 1, false, false, nil)
	p.auth.gate.reload(nil) // simulate a missing counter despite successful auth
	_, _, _, ok := p.guardPipeline(httptest.NewRecorder(), chatReq("ck-1"), domain.FormatOpenAIChat, "r", time.Now(), true)
	require.False(t, ok, "standalone gate compatibility must not bypass gateway limits")
	require.Zero(t, p.Inflight())
}
