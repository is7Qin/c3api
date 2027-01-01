// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// SIWCReviewFor only freezes the finalized dispatch. The worker rechecks it
// against the published view without retaining a lease or request-backed model.
func SIWCReviewFor(sel *Selection) (domain.SIWCReviewTicket, bool) {
	if sel == nil || sel.CredentialType.UpstreamFace() != credential.FaceSIWCPlatform {
		return domain.SIWCReviewTicket{}, false
	}
	pick, _ := sel.Handle.(*selection)
	if pick == nil || &pick.Selection != sel || pick.lease.acc == nil || pick.lease.released.Load() {
		return domain.SIWCReviewTicket{}, false
	}
	// A successful half-open claim replaces the due origin with a private receipt.
	if o := pick.lease.quota; o != nil && (o.Due() || o.check != nil) {
		return domain.SIWCReviewTicket{}, false
	}
	k, e := pick.identityRevision(), pick.failureEpoch()
	if k <= 0 || e <= 0 || sel.AccountID <= 0 || sel.TemplateID <= 0 || sel.CandidateFingerprint == "" ||
		len(sel.Model) > domain.ProbeMaxModelLen || strings.TrimSpace(sel.Model) == "" || !utf8.ValidString(sel.Model) {
		return domain.SIWCReviewTicket{}, false
	}
	pin, ok := siwcReviewPin(sel.ProxyID, sel.Egress)
	if !ok {
		return domain.SIWCReviewTicket{}, false
	}
	return domain.SIWCReviewTicket{
		AccountID: sel.AccountID, TemplateID: sel.TemplateID, Fingerprint: sel.CandidateFingerprint,
		IdentityRevision: k, FailureEpoch: e, Egress: pin, Model: strings.Clone(sel.Model),
	}, true
}

// Unlike continuation pins, only a proven direct client has a zero pin.
func siwcReviewPin(id *int64, c *egressapi.Client) (domain.EgressPin, bool) {
	if c == nil || c.Detached() || c.NoCompression() == nil {
		return domain.EgressPin{}, false
	}
	if id == nil {
		return domain.EgressPin{}, c.Spec == (egressapi.Spec{})
	}
	if *id <= 0 || c.Spec == (egressapi.Spec{}) {
		return domain.EgressPin{}, false
	}
	return domain.EgressPin{ProxyID: *id, Key: egressapi.ResourceKey(c)}, true
}

// SIWCReviewEgress checks current admission without reserving a slot, choosing
// a new line, or claiming a quota review. Nil means the worker must stop.
func (s *Scheduler) SIWCReviewEgress(t domain.SIWCReviewTicket) *egressapi.Client {
	key := HealthKey{t.AccountID, "*", t.Fingerprint, t.IdentityRevision}
	typ, current, leaf := s.currentCandidate(key, t.FailureEpoch, t.TemplateID)
	if current == nil || leaf == nil || leaf.runtime == nil || typ.UpstreamFace() != credential.FaceSIWCPlatform {
		return nil
	}
	if _, ok := s.admitSupplier(t.AccountID, current.acc.SupplierUserID); !ok {
		return nil
	}
	if s.health != nil {
		// As in AdmitNextRound, only quota barriers withhold the origin.
		if _, origin := s.health.reservationHealth(key, t.FailureEpoch, time.Time{}); origin == nil {
			return nil
		}
	}
	client := current.siwcReviewClient(leaf.runtime, t.Egress)
	// Both worker lookups must recheck the original permit last: an accepted
	// deletion can retire a quota barrier before its replacement is published.
	if !leaf.permit.open() {
		return nil
	}
	return client
}

func (av *snapshotStatic) siwcReviewClient(rt *sharedRuntime, pin domain.EgressPin) *egressapi.Client {
	client, id := av.egress, av.acc.ProxyID
	if set := av.egressSet; set != nil {
		m, ok := set.pinned(pin)
		if !ok || !set.usable(rt, m) {
			return nil
		}
		client, id = m.client, &m.id
	}
	if current, ok := siwcReviewPin(id, client); !ok || current != pin {
		return nil
	}
	return client
}
