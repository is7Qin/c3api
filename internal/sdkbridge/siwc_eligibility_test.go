// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

type reviewStore struct {
	epochRetryStore
	get        func(context.Context, int64) (*domain.Account, error)
	beforeCAS  func(context.Context)
	reason     string
	groupErr   error
	failOnce   bool
	groupPanic bool
}

func (s *reviewStore) GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error) {
	return s.get(ctx, id)
}

func (s *reviewStore) FailAccountCAS(ctx context.Context, id, k, e int64, source string, at time.Time, reason string) error {
	s.reason = reason
	if s.beforeCAS != nil {
		s.beforeCAS(ctx)
	}
	if s.failOnce {
		s.failOnce = false
		s.beforeCAS = nil
		return errors.New("private-transient")
	}
	if err := s.epochRetryStore.FailAccountCAS(ctx, id, k, e, source, at, reason); err != nil {
		return fmt.Errorf("private-write: %w", err)
	}
	return nil
}

func (s *reviewStore) GetAccountGroups(context.Context, int64) ([]int64, error) {
	if s.groupPanic {
		panic("private-group")
	}
	return []int64{91}, s.groupErr
}

type reviewPanicPublisher struct{}

func (reviewPanicPublisher) PublishGroups(context.Context, []int64) { panic("private-publisher") }

func reviewFixture(t *testing.T) (*reviewStore, domain.SIWCReviewTicket, *domain.AccountCredential, FailureDeps) {
	t.Helper()
	a := &domain.Account{ID: 7, TemplateID: 12, Enabled: true, IdentityRevision: 3, FailureEpoch: 8,
		Template: &domain.Template{ID: 12, CredentialType: credential.TypeSIWC},
		Ext:      &domain.AccountExt{AccountID: 7, CredentialType: credential.TypeSIWC, CodexOAuthToken: new("private-old")}}
	fp, err := canonicalFingerprint(a)
	require.NoError(t, err)
	ticket := domain.SIWCReviewTicket{AccountID: 7, TemplateID: 12, IdentityRevision: 3, FailureEpoch: 8, Fingerprint: fp, Model: "private-model"}
	require.True(t, ticket.MatchesAccount(a))
	cred := &domain.AccountCredential{AccountID: 7, CredentialType: credential.TypeSIWC, IdentityRevision: 3, FailureEpoch: 8,
		OAuthToken: "private-rotated", OAuthExpiresAt: new(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))}
	s := &reviewStore{epochRetryStore: epochRetryStore{acct: a}}
	s.get = s.GetAccount
	return s, ticket, cred, FailureDeps{Store: s, Latch: newFakeLatch2(), Failer: &fakeFailer2{}, Publisher: &fakeGroupPublisher{}}
}

func reviewClient(rt http.RoundTripper) *egressapi.Client {
	return egressapi.NewClient(egressapi.Spec{}, [egressapi.NumFlavours]*http.Client{
		egressapi.FlavourHTTP:          {Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { panic("wrong flavour") })},
		egressapi.FlavourNoCompression: {Transport: rt},
	})
}

func reviewStats(t *testing.T, w *SIWCEligibilityWorker) map[string]int64 {
	t.Helper()
	b, err := json.Marshal(w.Stats())
	require.NoError(t, err)
	var stats map[string]int64
	require.NoError(t, json.Unmarshal(b, &stats))
	require.Len(t, stats, 6)
	require.Equal(t, stats["eligibility_admitted"], stats["eligibility_inflight"]+stats["eligibility_confirmed"]+stats["eligibility_stale"]+stats["eligibility_unconfirmed"])
	return stats
}

func TestSIWCReviewWorker(t *testing.T) {
	for _, mode := range []string{"confirmed", "lost_CAS", "already_failed", "group_error", "retry_group_error", "retry_group_panic", "retry_publish_panic", "retry_publish"} {
		t.Run(mode, func(t *testing.T) {
			retry := strings.HasPrefix(mode, "retry_")
			if retry {
				ResetFailureRetryForTest()
			}
			synctest.Test(t, func(t *testing.T) {
				s, ticket, cred, deps := reviewFixture(t)
				logger, path := newEpochTestLogger(t)
				deps.Log, deps.WarnGate = logger, NewWarnGate(time.Minute, nil)
				if retry {
					defer NewFailureRetryWorker(defaultRetryWorker.log)
					defer ResetFailureRetryForTest()
					NewFailureRetryWorker(logger)
					s.failOnce = true
				}
				if mode == "group_error" || mode == "retry_group_error" {
					s.groupErr = errors.New("private-group")
				}
				s.groupPanic = mode == "retry_group_panic"
				pub := deps.Publisher.(*fakeGroupPublisher)
				if mode == "retry_publish_panic" {
					deps.Publisher = reviewPanicPublisher{}
				}
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				var order []string
				var auth string
				var deadlines []time.Time
				record := func(ctx context.Context, event string) {
					order = append(order, event)
					deadline, _ := ctx.Deadline()
					deadlines = append(deadlines, deadline)
				}
				s.get = func(ctx context.Context, id int64) (*domain.Account, error) {
					record(ctx, "account")
					return s.GetAccount(ctx, id)
				}
				read := func(ctx context.Context, id int64) (*domain.AccountCredential, error) {
					record(ctx, "credential")
					if id != ticket.AccountID {
						return nil, errors.New("wrong id")
					}
					return cred, nil
				}
				client := reviewClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
					record(r.Context(), "post")
					auth = headerValue(r.Header, "authorization")
					return &http.Response{Request: r, StatusCode: 403, ContentLength: int64(len(review403)), Body: io.NopCloser(strings.NewReader(review403))}, nil
				}))
				resolve := func(got domain.SIWCReviewTicket) *egressapi.Client {
					order = append(order, "resolve")
					if got != ticket {
						return nil
					}
					if mode == "already_failed" && auth != "" {
						s.acct.FailedAt = new(time.Now()) // another verdict won just before handoff
					}
					return client
				}
				var writeErr error
				s.beforeCAS = func(ctx context.Context) {
					cancel() // cancellation after acceptance must not cancel the write
					record(ctx, "cas")
					writeErr = ctx.Err()
					if mode == "lost_CAS" {
						s.acct.FailureEpoch++
					}
				}
				w := NewSIWCEligibilityWorker(deps, read, resolve)
				require.Equal(t, "siwc-eligibility", w.Name())
				require.NoError(t, w.Start(parent))
				start := time.Now()
				require.True(t, w.TrySubmit(ticket))
				synctest.Wait()
				require.NoError(t, w.Close(t.Context()))
				if mode == "already_failed" {
					require.Zero(t, s.casCalls+s.fallbackCalls)
					require.Empty(t, pub.snapshot())
					require.Contains(t, readEpochLog(t, path), "dropped_already_failed", "the shared warning budget must not be consumed silently")
					return
				}
				require.Equal(t, []string{"account", "credential", "resolve", "post", "account", "credential", "resolve", "cas"}, order)
				for _, d := range deadlines[:5] {
					require.Equal(t, 8*time.Second, d.Sub(start))
				}
				require.Equal(t, 5*time.Second, deadlines[5].Sub(start))
				require.NoError(t, writeErr)
				require.Equal(t, "Bearer private-rotated", auth)
				require.Equal(t, []int64{3}, s.gotK)
				require.Equal(t, []int64{8}, s.gotE)
				require.Zero(t, s.fallbackCalls)
				require.NotContains(t, s.reason, "private-")
				require.NotContains(t, s.reason, reviewCode)
				log := readEpochLog(t, path)
				require.Contains(t, log, `"level":"warn"`)
				require.Contains(t, log, `"account_id":7`)
				require.Contains(t, log, `"ineligible_confirmed"`)
				require.NotContains(t, log, "private-")
				require.NotContains(t, log, "https://")
				require.NotContains(t, log, reviewCode)
				require.EqualValues(t, 1, reviewStats(t, w)["eligibility_confirmed"])
				failed := deps.Failer.(*fakeFailer2).failed
				if mode == "lost_CAS" {
					require.Contains(t, log, `"handoff_failed":true`)
					require.Nil(t, s.acct.FailedAt)
					require.Empty(t, failed)
					require.Empty(t, pub.snapshot())
					return
				}
				if retry {
					require.Contains(t, log, `"handoff_failed":true`, "a retry does not turn the first write into a success")
				}
				require.NotNil(t, s.acct.FailureSource)
				require.Equal(t, "ineligible", *s.acct.FailureSource)
				require.Equal(t, []int64{7}, failed)
				if strings.HasSuffix(mode, "_panic") {
					require.Contains(t, log, "worker loop panicked", "the supervised retry must still observe the failure")
					require.Empty(t, pub.snapshot())
				} else if s.groupErr != nil {
					require.Contains(t, log, "account groups lookup failed", "preserve the existing warning without the raw error")
					require.Empty(t, pub.snapshot())
				} else {
					require.Equal(t, [][]int64{{91}}, pub.snapshot())
					d, _ := pub.publishCtx.Deadline()
					require.Equal(t, time.Second, d.Sub(start))
				}
			})
		})
	}
}

func TestSIWCReviewWorkerRejectsStaleAndUnconfirmed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		posts  int
		bucket string
	}{
		{"missing_expiry", 0, "stale"}, {"expired", 0, "stale"}, {"empty_token", 0, "stale"},
		{"wrong_credential", 0, "stale"}, {"credential_K", 0, "stale"}, {"credential_E", 0, "stale"},
		{"credential_type", 0, "stale"}, {"no_route", 0, "stale"}, {"no_client", 0, "stale"}, {"no_transport", 0, "stale"},
		{"changed_token", 1, "stale"}, {"changed_K", 1, "stale"}, {"changed_E", 1, "stale"},
		{"changed_template", 1, "stale"}, {"disabled", 1, "stale"}, {"failed", 1, "stale"}, {"deleted", 1, "stale"},
		{"changed_egress", 1, "stale"}, {"lost_route", 1, "stale"}, {"lost_transport", 1, "stale"}, {"expired_late", 1, "stale"},
		{"lost_typed_nil_transport", 1, "stale"}, {"detached", 1, "stale"}, {"late_recheck", 1, "unconfirmed"},
		{"account_error", 0, "unconfirmed"}, {"credential_error", 1, "unconfirmed"}, {"http_error", 1, "unconfirmed"},
		{"upgrade", 1, "unconfirmed"}, {"other_response", 1, "unconfirmed"}, {"cancel_at_resolve", 1, "unconfirmed"}, {"panic", 1, "unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, ticket, cred, deps := reviewFixture(t)
				logger, path := newEpochTestLogger(t)
				deps.Log = logger
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
				switch tc.name {
				case "account_error":
					s.get = func(context.Context, int64) (*domain.Account, error) { return nil, errors.New("private-db") }
				case "missing_expiry":
					cred.OAuthExpiresAt = nil
				case "expired":
					cred.OAuthExpiresAt = new(now)
				case "empty_token":
					cred.OAuthToken = "  "
				case "wrong_credential":
					cred.AccountID++
				case "credential_K":
					cred.IdentityRevision++
				case "credential_E":
					cred.FailureEpoch++
				case "credential_type":
					cred.CredentialType = credential.TypeCodexOAuth
				}
				posts := 0
				read := func(context.Context, int64) (*domain.AccountCredential, error) {
					if posts > 0 && tc.name == "credential_error" {
						return nil, errors.New("private-db")
					}
					return cred, nil
				}
				upgradeBody := &reviewHTTPBody{Reader: strings.NewReader(review403)}
				client := reviewClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
					posts++
					status := 403
					switch tc.name {
					case "changed_token":
						cred.OAuthToken = "private-new"
					case "changed_K":
						s.acct.IdentityRevision++
					case "changed_E":
						s.acct.FailureEpoch++
					case "changed_template":
						s.acct.Template.ID++
					case "disabled":
						s.acct.Enabled = false
					case "failed":
						s.acct.FailedAt = &now
					case "deleted":
						s.acct.DeletedAt = &now
					case "changed_egress":
						s.acct.ProxyID = new(int64(2))
					case "expired_late":
						now = *cred.OAuthExpiresAt
					case "late_recheck":
						<-time.After(7 * time.Second) // virtual time within the shared 8s budget
					case "http_error":
						return nil, errors.New("private-network")
					case "upgrade":
						return &http.Response{Request: r, StatusCode: 101, Body: upgradeBody, ContentLength: -1}, nil
					case "other_response":
						status = 429
					case "panic":
						panic("private-panic")
					}
					return &http.Response{Request: r, StatusCode: status, Body: io.NopCloser(strings.NewReader(review403)), ContentLength: int64(len(review403))}, nil
				}))
				resolve := func(domain.SIWCReviewTicket) *egressapi.Client {
					switch {
					case tc.name == "no_route" || (posts > 0 && tc.name == "lost_route"):
						return nil
					case tc.name == "no_client":
						return &egressapi.Client{}
					case tc.name == "no_transport" || (posts > 0 && tc.name == "lost_transport"):
						return reviewClient(nil)
					case tc.name == "lost_typed_nil_transport" && posts > 0:
						return reviewClient((*http.Transport)(nil))
					case tc.name == "detached" && posts > 0:
						client.MarkDetached()
					case tc.name == "late_recheck" && posts > 0:
						<-time.After(2 * time.Second)
					case tc.name == "cancel_at_resolve" && posts > 0:
						cancel()
					}
					return client
				}
				w := NewSIWCEligibilityWorker(deps, read, resolve)
				w.now = func() time.Time { return now }
				require.NoError(t, w.Start(parent))
				require.True(t, w.TrySubmit(ticket))
				if tc.name == "late_recheck" {
					<-time.After(10 * time.Second)
				}
				synctest.Wait()
				if tc.name == "upgrade" {
					require.Zero(t, reviewStats(t, w)["eligibility_inflight"], "permit returned before shutdown")
					require.Equal(t, 1, upgradeBody.closes)
					require.Zero(t, upgradeBody.reads)
				}
				require.NoError(t, w.Close(t.Context()))
				require.Equal(t, tc.posts, posts)
				require.Zero(t, s.casCalls+s.fallbackCalls)
				require.Empty(t, deps.Latch.(*fakeLatch2).m)
				require.Empty(t, deps.Failer.(*fakeFailer2).failed)
				require.Empty(t, deps.Publisher.(*fakeGroupPublisher).snapshot())
				require.EqualValues(t, 1, reviewStats(t, w)["eligibility_"+tc.bucket])
				log := readEpochLog(t, path)
				require.Contains(t, log, `"`+tc.bucket+`"`)
				require.NotContains(t, log, "private-")
			})
		})
	}
}

func TestSIWCReviewWorkerRequiresFences(t *testing.T) {
	s, _, cred, deps := reviewFixture(t)
	read := func(context.Context, int64) (*domain.AccountCredential, error) { return cred, nil }
	resolve := func(domain.SIWCReviewTicket) *egressapi.Client { return nil }
	for _, bad := range []FailureDeps{
		{Store: struct {
			FailureStore
			casStoreTemplate
		}{s, s}, Latch: deps.Latch, Failer: deps.Failer},
		{Store: &epochRetryStore{}, Latch: deps.Latch, Failer: deps.Failer},
		{Store: s, Failer: deps.Failer}, {Store: s, Latch: deps.Latch},
		{Store: (*reviewStore)(nil), Latch: deps.Latch, Failer: deps.Failer},
		{Store: s, Latch: (*fakeLatch2)(nil), Failer: deps.Failer},
		{Store: s, Latch: deps.Latch, Failer: (*fakeFailer2)(nil)},
	} {
		require.Panics(t, func() { NewSIWCEligibilityWorker(bad, read, resolve) })
	}
	require.Panics(t, func() { NewSIWCEligibilityWorker(deps, nil, resolve) })
	require.Panics(t, func() { NewSIWCEligibilityWorker(deps, read, nil) })
}

func TestSIWCReviewLifecycle(t *testing.T) {
	for _, mode := range []string{"capacity", "rolling_minute", "parent_cancel", "close_budget", "timeout", "panic"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, ticket, cred, deps := reviewFixture(t)
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				var entered atomic.Int64
				release, first, timedOut := make(chan struct{}), make(chan struct{}), make(chan struct{})
				s.get = func(ctx context.Context, id int64) (*domain.Account, error) {
					entered.Add(1)
					switch mode {
					case "capacity":
						if id == 1 {
							<-first
						} else {
							<-release
						}
					case "parent_cancel":
						<-ctx.Done()
					case "close_budget":
						<-ctx.Done()
						<-release
					case "timeout":
						<-ctx.Done()
						if id == 1 {
							close(timedOut)
						}
					case "panic":
						panic("private-panic")
					}
					return nil, ctx.Err()
				}
				w := NewSIWCEligibilityWorker(deps, func(context.Context, int64) (*domain.AccountCredential, error) { return cred, nil }, func(domain.SIWCReviewTicket) *egressapi.Client { return nil })
				now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
				w.now = func() time.Time { return now }
				submit := func(id int64) bool { ticket.AccountID = id; return w.TrySubmit(ticket) }
				require.False(t, submit(1))
				require.NoError(t, w.Start(parent))
				require.True(t, submit(1))
				synctest.Wait()
				switch mode {
				case "capacity":
					require.False(t, submit(1))
					for id := int64(2); id <= 4; id++ {
						require.True(t, submit(id))
					}
					require.False(t, submit(5))
					synctest.Wait()
					require.EqualValues(t, 4, reviewStats(t, w)["eligibility_inflight"])
					close(release)
					synctest.Wait()
					require.EqualValues(t, 4, entered.Load(), "no delayed fifth task")
					require.EqualValues(t, 1, reviewStats(t, w)["eligibility_inflight"])
					now = now.Add(61 * time.Second)
					require.False(t, submit(1), "a running review still owns its gate past a minute")
					close(first)
					synctest.Wait()
					require.True(t, submit(1))
				case "rolling_minute":
					now = now.Add(time.Second)
					require.False(t, submit(1), "a finished review still owns its minute")
					for id := int64(2); id <= 64; id++ {
						require.True(t, submit(id))
						synctest.Wait()
					}
					now = now.Add(58 * time.Second)
					require.False(t, submit(65))
					require.False(t, submit(1))
					now = now.Add(time.Second)
					require.True(t, submit(1), "rejection must not slide the gate")
					synctest.Wait()
					require.False(t, submit(65), "only the first gate expired")
					now = now.Add(time.Second)
					require.True(t, submit(65))
					require.False(t, submit(1), "do not evict a live gate")
				case "parent_cancel":
					cancel()
					synctest.Wait()
					require.False(t, submit(2))
				case "close_budget":
					ctx, stop := context.WithTimeout(t.Context(), time.Second)
					defer stop()
					require.ErrorIs(t, w.Close(ctx), context.DeadlineExceeded)
					require.False(t, submit(2))
					require.EqualValues(t, 1, reviewStats(t, w)["eligibility_inflight"])
					close(release)
				case "timeout":
					start := time.Now()
					<-timedOut
					require.Equal(t, 8*time.Second, time.Since(start))
					synctest.Wait()
					require.EqualValues(t, 1, reviewStats(t, w)["eligibility_unconfirmed"])
					require.True(t, submit(2))
				case "panic":
					require.EqualValues(t, 1, reviewStats(t, w)["eligibility_unconfirmed"])
					require.True(t, submit(2))
				}
				require.NoError(t, w.Close(t.Context()))
				require.NoError(t, w.Start(t.Context()))
				require.False(t, submit(100))
				stats := reviewStats(t, w)
				require.Zero(t, stats["eligibility_inflight"])
				require.GreaterOrEqual(t, stats["eligibility_suppressed"], int64(2))
			})
		})
	}
}
