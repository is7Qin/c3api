// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// Check once at snapshot construction, not while scanning or reserving. The
// normal fingerprint gate validates host/port; Files also forbids URL prefixes.
func filesTemplate(t *domain.Template) bool {
	if !credential.SupportsManagedFiles(t.CredentialType) || t.Upstream != nil {
		return false
	}
	formats := t.SupportedFormats
	if !slices.Contains(formats, domain.FormatOpenAIResponses) ||
		len(formats) != 1 && (len(formats) != 2 || !slices.Contains(formats, domain.FormatOpenAIResponsesWS)) {
		return false
	}
	u, err := url.Parse(t.BaseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(t.BaseURL, "?#") ||
		u.Path != "" && u.Path != "/" || u.RawPath != "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
}

// AdmissionPin constrains the first lease to one resolved identity.
type AdmissionPin struct {
	AccountID        int64
	Fingerprint      string
	IdentityRevision int64
}

// FirstReservation is scoped to one nonblocking scan. Pin overrides Prefer.
// Watch is optional: the caller owns the ticket and must close it even on success.
// Busy reports capacity-only misses on failure; PreferredBusy means we stopped
// before spill. Preferred reports a successful preferred-phase reservation.
// Contended means a valid pin lost both CASes with headroom: retryable, not
// stale, but not evidence to wait. The result fields reset on each call.
type FirstReservation struct {
	Prefer bool
	Pin    *AdmissionPin
	Watch  *admission.Ticket
	Grant  *admission.Signal // Cleared on matching reservation or confirmed full retry.

	Reserved      *admission.Signal // Watched success; a ticket may have won during the recheck.
	Busy          bool
	PreferredBusy bool
	Preferred     bool
	Contended     bool
}

// ReserveFirst uses the ordinary reservation gates. A blocked caller must build
// a fresh plan to retry; after success, use ReserveAttempt for real failover.
func (s *Scheduler) ReserveFirst(plan *AttemptPlan, first *FirstReservation) (*Selection, Attempt, error) {
	if first != nil {
		first.Reserved = nil
		first.Busy, first.PreferredBusy, first.Preferred, first.Contended = false, false, false, false
	}
	if plan != nil && plan.reservationStarted {
		return nil, Attempt{}, ErrAttemptsExhausted
	}
	v := s.view.Load()
	sel, attempt, err := s.reserveOnView(plan, v, first)
	if first != nil && err == nil {
		if first.Grant != nil || first.Watch != nil {
			first.Reserved = &v.static.byID[sel.AccountID].runtime.availability
			if first.Grant == first.Reserved {
				first.Grant = nil
			}
		}
		first.Busy, first.PreferredBusy = false, false
		first.Preferred = plan.affinitySet && plan.affinPhase == 0
	}
	return sel, attempt, err
}

// CanonicalClass is the matched route's class, including default-bucket fallback.
func (p *selectSession) CanonicalClass() string {
	if p == nil || p.route == nil {
		return ""
	}
	return p.route.RouteClassID
}

// BindingOnly is a cold, pre-selection check for an unambiguous binding lookup.
// A native or bypass-capable candidate in any lane requires actual selection.
func (p *selectSession) BindingOnly() bool {
	if p == nil || p.route == nil || p.total == 0 {
		return false
	}
	r := p.route
	return allCandidateTypes(r.Primary, r.Explore.Ordered, r.Degraded, func(t credential.Type) bool {
		return !t.SupportsContinuation() && !skipContinuationFor(t)
	})
}

// Only a positive cap denial after all the other gates can arm a watch.
func (f *FirstReservation) noteMiss(plan *AttemptPlan, rt *sharedRuntime, id int64, limit int, full bool) {
	if !full {
		f.Contended = f.Pin != nil
		return
	}
	if limit <= 0 {
		return
	}
	if f.Grant == &rt.availability {
		f.Grant = nil
	}
	f.Busy = true
	if f.Prefer && f.Pin == nil && plan.affinitySet && plan.affinPhase == 0 {
		f.PreferredBusy = true
	}
	if f.Watch != nil {
		f.Watch.Watch(admission.Target{ID: id, Signal: &rt.availability, Limit: limit})
	}
}
