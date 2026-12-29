// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/egress"
	"github.com/is7qin/c3api/pkg/logx"
)

// SIWCEligibilityWorker owns only independent account reviews. It has no
// queue, request context, cached Auth or access to a business request body.
type SIWCEligibilityWorker struct {
	deps     FailureDeps
	accounts casStoreTemplate
	read     func(context.Context, int64) (*domain.AccountCredential, error)
	resolve  func(domain.SIWCReviewTicket) *egress.Client
	now      func() time.Time

	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	closed  bool
	drained chan struct{}
	gates   [64]siwcReviewGate
	stats   siwcReviewStats
}

type siwcReviewGate struct {
	accountID int64
	until     time.Time
	running   bool
}

type siwcReviewStats struct {
	Admitted    int64 `json:"eligibility_admitted"`
	Suppressed  int64 `json:"eligibility_suppressed"`
	Inflight    int64 `json:"eligibility_inflight"`
	Stale       int64 `json:"eligibility_stale"`
	Confirmed   int64 `json:"eligibility_confirmed"`
	Unconfirmed int64 `json:"eligibility_unconfirmed"`
}

func NewSIWCEligibilityWorker(deps FailureDeps,
	read func(context.Context, int64) (*domain.AccountCredential, error),
	resolve func(domain.SIWCReviewTicket) *egress.Client,
) *SIWCEligibilityWorker {
	store, cas := deps.Store.(casStore)
	accounts, expanded := deps.Store.(casStoreTemplate)
	if !cas || !expanded || missingReviewPort(deps.Store) || missingReviewPort(deps.Latch) ||
		missingReviewPort(deps.Failer) || read == nil || resolve == nil {
		panic("sdkbridge: incomplete fenced SIWC eligibility dependencies")
	}
	if groups, ok := deps.Store.(GroupSource); ok && deps.Publisher != nil {
		n := &siwcReviewNotifications{deps.Store, store, accounts, groups, deps.Publisher}
		deps.Store, deps.Publisher = n, n
	}
	return &SIWCEligibilityWorker{deps: deps, accounts: accounts, read: read, resolve: resolve, now: time.Now, drained: make(chan struct{})}
}

// A typed nil behind a required interface is also a wiring error.
func missingReviewPort(port any) bool {
	v := reflect.ValueOf(port)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Func, reflect.Map, reflect.Slice, reflect.Chan:
		return v.IsNil()
	}
	return false
}

// FailureDeps logs lookup errors verbatim and detaches publication from
// cancellation. Keep its CAS and retry ports intact; only adapt notifications.
type siwcReviewNotifications struct {
	FailureStore
	casStore
	casStoreTemplate
	GroupSource
	GroupPublisher
}

// Retries run outside the review's recovery scope. Preserve the retry loop's
// supervision and restart, but never send it the original panic value.
func maskReviewNotificationPanic() {
	if recover() != nil {
		panic("SIWC eligibility notification panicked")
	}
}

func (n *siwcReviewNotifications) GetAccountGroups(ctx context.Context, id int64) ([]int64, error) {
	defer maskReviewNotificationPanic()
	groups, err := n.GroupSource.GetAccountGroups(ctx, id)
	if err != nil {
		return nil, errors.New("eligibility group lookup failed")
	}
	return groups, nil
}

func (n *siwcReviewNotifications) PublishGroups(ctx context.Context, ids []int64) {
	defer maskReviewNotificationPanic()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	n.GroupPublisher.PublishGroups(ctx, ids)
}

func (*SIWCEligibilityWorker) Name() string { return "siwc-eligibility" }

func (w *SIWCEligibilityWorker) Stats() any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

func (w *SIWCEligibilityWorker) Start(parent context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed && w.ctx == nil {
		w.ctx, w.cancel = context.WithCancel(parent)
	}
	return nil
}

func (w *SIWCEligibilityWorker) Close(ctx context.Context) error {
	w.mu.Lock()
	w.closed = true
	cancel, active := w.cancel, w.stats.Inflight
	w.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if active == 0 {
		return nil
	}
	select {
	case <-w.drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TrySubmit reserves both limits before starting any work. A running entry
// remains pinned even if a dependency ignores cancellation for over a minute.
func (w *SIWCEligibilityWorker) TrySubmit(t domain.SIWCReviewTicket) bool {
	w.mu.Lock()
	gate := w.reserveLocked(t.AccountID)
	if gate == nil {
		w.stats.Suppressed++
		w.mu.Unlock()
		return false
	}
	w.stats.Admitted++
	w.stats.Inflight++
	parent := w.ctx
	w.mu.Unlock()
	worker.GoRecover(w.Name(), w.deps.Log, func() { w.review(parent, t, gate) })
	return true
}

func (w *SIWCEligibilityWorker) reserveLocked(id int64) *siwcReviewGate {
	if id <= 0 || w.closed || w.ctx == nil || w.ctx.Err() != nil || w.stats.Inflight >= 4 {
		return nil
	}
	now := w.now()
	var free *siwcReviewGate
	for i := range w.gates {
		g := &w.gates[i]
		if !g.running && !g.until.After(now) {
			free = g
		} else if g.accountID == id {
			return nil
		}
	}
	if free != nil {
		*free = siwcReviewGate{accountID: id, until: now.Add(time.Minute), running: true}
	}
	return free
}

const (
	reviewStale       = "stale"
	reviewConfirmed   = "ineligible_confirmed"
	reviewUnconfirmed = "unconfirmed"
)

func (w *SIWCEligibilityWorker) finish(g *siwcReviewGate, outcome string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	g.running = false
	w.stats.Inflight--
	switch outcome {
	case reviewStale:
		w.stats.Stale++
	case reviewConfirmed:
		w.stats.Confirmed++
	default:
		w.stats.Unconfirmed++
	}
	if w.closed && w.stats.Inflight == 0 {
		close(w.drained)
	}
}

func (w *SIWCEligibilityWorker) review(parent context.Context, t domain.SIWCReviewTicket, g *siwcReviewGate) {
	outcome, status, handoffFailed := reviewUnconfirmed, 0, false
	defer func() {
		// GoRecover normally logs the panic value. Never let a value from
		// credential reads, SDK/transport or the failure chain escape here.
		panicked := recover() != nil
		defer w.finish(g, outcome)
		w.deps.Log.Warn("SIWC eligibility review", logx.Int64("account_id", t.AccountID), logx.String("outcome", outcome),
			logx.Int("http_status", status), logx.Bool("handoff_failed", handoffFailed), logx.Bool("panicked", panicked))
	}()
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	token, rt, err := w.current(ctx, t)
	if err != nil || ctx.Err() != nil {
		return
	}
	if rt == nil {
		outcome = reviewStale
		return
	}
	status, confirmed := checkSIWCEligibility(ctx, rt, token, t.Model)
	if confirmed == nil {
		return
	}
	after, _, err := w.current(ctx, t)
	if err != nil || ctx.Err() != nil {
		return
	}
	if token != after {
		outcome = reviewStale
		return
	}

	// Evidence is accepted, not necessarily persisted. CAS and any retry use
	// only the dispatch fences, never a newly observed K/E.
	outcome = reviewConfirmed
	write, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	handoffFailed = HandleFailure(write, w.deps, CredentialFailure{
		AccountID: t.AccountID, SourceRevision: t.IdentityRevision, SourceFailureEpoch: t.FailureEpoch, Cause: confirmed,
	}) != nil
}

// The expanded account proves the ticket and route, not the rotating token.
// Read AT/K/E together, then consult the live scheduler view on each pass.
func (w *SIWCEligibilityWorker) current(ctx context.Context, t domain.SIWCReviewTicket) (string, http.RoundTripper, error) {
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	a, err := w.accounts.GetAccountWithTemplate(ctx, t.AccountID)
	if err != nil || ctx.Err() != nil || !t.MatchesAccount(a) {
		return "", nil, err
	}
	c, err := w.read(ctx, t.AccountID)
	if err != nil || ctx.Err() != nil || c == nil || c.AccountID != t.AccountID || c.CredentialType != a.Template.CredentialType ||
		c.IdentityRevision != t.IdentityRevision || c.FailureEpoch != t.FailureEpoch || strings.TrimSpace(c.OAuthToken) == "" || c.OAuthExpiresAt == nil {
		return "", nil, err
	}
	client := w.resolve(t)
	if client == nil || client.Detached() || !c.OAuthExpiresAt.After(w.now()) {
		return "", nil, nil
	}
	hc := client.NoCompression()
	if hc == nil || missingReviewPort(hc.Transport) {
		return "", nil, nil
	}
	return c.OAuthToken, hc.Transport, nil
}
