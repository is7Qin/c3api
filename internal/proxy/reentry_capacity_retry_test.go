// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

func newReentryRetry(t *testing.T, rt http.RoundTripper, transport domain.CodexResponsesTransport) *retryFixture {
	t.Helper()
	f := &retryFixture{universe: true}
	store := &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}
	f.setupRetry(t, rt, transport, 2, nil, rule.New(rule.Config{}, store, nil, &f.health, nil))
	return f
}

func stageRetryTransfer(t *testing.T, f *retryFixture) *domain.Account {
	t.Helper()
	before := f.sched.View()
	next, ext := *f.accounts[0], *f.accounts[0].Ext
	next.ID, ext.AccountID, next.Ext = 3, 3, &ext
	f.sched.Loader().(wsUniverse).accs[10] = []*domain.Account{&next, f.accounts[1]}
	require.NoError(t, f.sched.InvalidateAllSync())
	require.Same(t, before, f.sched.View())
	return &next
}

// Both reads still see the original matching material. Only the scheduler can
// notice that its dispatch permit was closed while publication is stalled.
type reentryReviewStore struct{ finalFailureStore }

func (s *reentryReviewStore) GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error) {
	return s.GetAccount(ctx, id)
}

func TestReentrySIWCReviewWorker(t *testing.T) {
	for _, phase := range []string{"before probe", "during probe"} {
		t.Run(phase, func(t *testing.T) {
			up, ws := newCodexWSCloseUpstream(t, websocket.StatusInternalError, protocolMetadataFrame)
			rt, post := reviewLoopback(t, up.URL, 403)
			f := newReentryRetry(t, rt, domain.CodexResponsesTransportWS)
			f.useSIWC(t)
			for _, a := range f.accounts {
				a.Ext.BindingID = a.ID + 100
			}
			f.reload(t)
			pinWSRoute(f.Proxy, 1, 2)
			a := f.accounts[0]
			store := &reentryReviewStore{finalFailureStore{fakeFailureStore: &f.failures, account: a}}
			worker := sdkbridge.NewSIWCEligibilityWorker(sdkbridge.FailureDeps{Store: store, Failer: f.sched, Latch: latch.NewLatchStore()},
				func(context.Context, int64) (*domain.AccountCredential, error) {
					c := domain.CredentialFromExt(a.Ext)
					c.IdentityRevision, c.FailureEpoch = a.IdentityRevision, a.FailureEpoch
					return &c, nil
				}, f.sched.SIWCReviewEgress)
			require.NoError(t, worker.Start(t.Context()))
			t.Cleanup(func() { require.NoError(t, worker.Close(context.Background())) })
			f.siwcEligibility = worker
			if phase == "before probe" {
				f.SetAttemptLogs(retryInterrupt{&f.attempts, func() { stageRetryTransfer(t, f) }})
				post.release()
			}
			require.Equal(t, 502, f.serve(contResponsesReq(retryRequest)).Code)
			wantPosts := 0
			if phase == "during probe" {
				post.wait(t, worker)
				stageRetryTransfer(t, f)
				post.release()
				wantPosts = 1
			}
			eventually(t, "review finished", func() bool { return reviewStats(t, worker)["eligibility_inflight"] == 0 })
			require.NoError(t, worker.Close(t.Context()))
			require.EqualValues(t, wantPosts, post.calls.Load())
			require.Zero(t, store.writes)
			require.Equal(t, 1+wantPosts, store.reads)
			require.EqualValues(t, 1, reviewStats(t, worker)["eligibility_stale"])
			require.Equal(t, a.ID, f.replayFailure(t, ws, 0, CommitNotSent).AccountID)
		})
	}
}

type retryScanGate struct {
	entered chan int64
	resume  chan struct{}
}

func (g retryScanGate) AdmitSupplierAccount(id, _ int64) (domain.SupplierFinance, bool) {
	g.entered <- id
	<-g.resume
	return domain.SupplierFinance{}, true
}

// Park ReservePrevious on its original leaf, before its permit precheck.
// Only the successor ever occupies the shared slot during this retry.
func holdRetrySuccessor(t *testing.T, f *retryFixture) func() {
	t.Helper()
	gate := retryScanGate{make(chan int64), make(chan struct{})}
	defer close(gate.resume)
	f.sched.SetSupplierAdmission(gate)
	select {
	case id := <-gate.entered:
		require.EqualValues(t, 1, id)
	case <-time.After(10 * time.Second):
		t.Fatal("retry did not reach the original account")
	}
	f.sched.SetSupplierAdmission(nil)
	ri, ok := f.sched.Runtime(1)
	require.True(t, ok)
	require.Zero(t, ri.Concurrency)
	f.accounts[0] = stageRetryTransfer(t, f)
	publishTestRoutes(t, f.sched)
	hold, _ := f.hold(t, domain.FormatOpenAIResponses)
	require.EqualValues(t, 3, hold.AccountID)
	return hold.Handle.Release
}

func TestReentryCapacityRetry(t *testing.T) {
	for _, hint := range []string{"", "2"} {
		for _, stage := range []string{"pending", "pending busy", "published", "scan busy", "live busy", "live"} {
			t.Run(stage+"/hint="+hint, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var calls atomic.Int32
					f := newReentryRetry(t, roundTripperFuncProxy(func(r *http.Request) (*http.Response, error) {
						_ = r.Body.Close()
						if calls.Add(1) == 1 {
							return capacityReply(r, capacityBody, hint), nil
						}
						return reasoningReply(r, 200, sseData("", responsesWSCompletedFrame)), nil
					}), domain.CodexResponsesTransportHTTP)
					q, flow := wireObserverHarness(t, f.Proxy)
					start := time.Now()
					out := make(chan *httptest.ResponseRecorder, 1)
					go func() { out <- f.serve(contResponsesReq(retryRequest)) }()
					synctest.Wait()
					n, _ := f.waiting.Depth()
					require.Equal(t, 1, n)
					require.Equal(t, 1, int(calls.Load()))
					require.Zero(t, q.GlobalInflight())
					var release func()
					if stage == "pending busy" || stage == "live busy" {
						hold, _ := f.hold(t, domain.FormatOpenAIResponses)
						require.EqualValues(t, 1, hold.AccountID)
						release = hold.Handle.Release
					}
					status, ids := 429, []int64{1}
					switch stage {
					case "scan busy":
						release = holdRetrySuccessor(t, f)
					case "live busy":
						status, ids = 200, []int64{1, 2}
					case "live":
						status, ids = 200, []int64{1, 1}
					default:
						before := f.sched.View()
						next := stageRetryTransfer(t, f)
						if stage == "published" {
							publishTestRoutes(t, f.sched)
							f.accounts[0] = next
							require.NotSame(t, before, f.sched.View())
						}
					}
					w := <-out
					if release != nil {
						release()
					}
					delay := 5 * time.Second
					if hint != "" {
						delay = 2 * time.Second
					}
					require.GreaterOrEqual(t, time.Since(start), delay)
					require.Less(t, time.Since(start), delay+time.Second)
					require.Equal(t, len(ids), int(calls.Load()))
					require.Equal(t, status, w.Code)
					requireCapacityFlow(t, q, flow, ids)
					requireCapacityHealth(t, f)
					row := f.drain(t, 1, status)
					require.Equal(t, ids[len(ids)-1], row.AccountID)
					if status == 429 {
						require.NotNil(t, row.AttemptOrdinal)
						require.EqualValues(t, 1, *row.AttemptOrdinal)
					}
				})
			})
		}
	}
}
