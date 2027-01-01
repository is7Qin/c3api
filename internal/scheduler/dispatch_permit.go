// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"sync/atomic"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// Old leaves and leases can retain this bit, never a chain of configurations.
type dispatchPermit struct{ closed atomic.Bool }

func (p *dispatchPermit) open() bool { return p != nil && !p.closed.Load() }

// Always read the original permit after the quota decision, including after
// the claim CAS. Closing a permit never cancels work authorized before it.
func (p *selection) dispatchOpen() bool {
	return p != nil && p.lease.acc != nil && p.lease.acc.permit.open() && !p.lease.released.Load()
}

type dispatchAccount struct {
	permit    *dispatchPermit
	proof     quotaAccountProof
	bindingID int64 // cold ownership evidence, even without a routing leaf
}

// A fresh leaf receives the authority for A; a nil leaf is an ungrouped A.
// BPS does not change dispatch identity when its transport changes.
func (d dispatchAccount) accept(ch credential.Channel, proof quotaAccountProof, key admission.ResourceKey, leaf *accountSnapshot) dispatchAccount {
	replaced := key.Kind == admission.BindingResource && d.bindingID != 0 && d.bindingID != key.ID
	if ch == credential.ChannelCodex {
		if proof.revision == 0 || proof.revision < d.proof.revision {
			// A downgrade cannot replace the trusted identity or authorize a
			// weaker leaf. The original permit remains separately revocable.
			if leaf != nil {
				leaf.permit = nil
			}
			return d
		}
		replaced = replaced || proof.replaces(d.proof.revision, d.proof.fingerprint)
		d.proof = proof
	}
	// A missing B cannot erase the evidence needed for a later transfer.
	// A different positive B ends the old lease's authority, even at equal I/K.
	if key.Kind == admission.BindingResource {
		d.bindingID = key.ID
	}
	if d.permit != nil && replaced {
		d.permit.closed.Store(true)
		d.permit = nil
	}
	if d.permit == nil {
		if leaf != nil && leaf.permit.open() {
			d.permit = leaf.permit
		} else {
			d.permit = new(dispatchPermit)
		}
	}
	if leaf != nil {
		leaf.permit = d.permit
	}
	return d
}

// Publisher lock only, after both grouped and ungrouped parsing have succeeded.
// Full scans replace the live set; a partial read can only supply positive facts.
func (s *Scheduler) acceptDispatch(next *StaticView, all []*domain.Account, before *healthView) []receiverUpdate {
	// Resolve the final capacity before comparing limits. A reused leaf can
	// come from an unpublished stage, so it needs the same check as a new one.
	next.handoffBindings(s.publisher.pending, s.view.Load())
	var receivers []receiverUpdate
	previous := s.accounts.dispatch
	current := previous
	if all != nil && previous != nil {
		current = make(map[int64]dispatchAccount, min(len(previous), len(all)))
	}
	base := s.publisher.targetLocked()
	for id, f := range next.facts {
		c, limit := f.account.capacity, f.planKey.maxConcurrency
		if c.availability.NeedsReceiver(limit) {
			receivers = append(receivers, receiverUpdate{c, limit})
		}
		ch := credential.ChannelOf(f.planKey.credentialType)
		if ch == credential.ChannelStaticKey {
			continue
		}
		if current == nil {
			current = make(map[int64]dispatchAccount)
		}
		if old, _ := base.Account(id); old == f.account {
			// Never write even the same pointer to a reused published leaf.
			if all != nil {
				current[id] = previous[id]
			}
			continue
		}
		current[id] = previous[id].accept(ch, quotaProofOf(&f.static.acc, f.fingerprint), c.key, f.account)
	}
	if all == nil {
		// A loader without a universe can still prove a transfer on its
		// full group scan. Absence alone never revokes a permit.
		if _, hasUniverse := s.loader.(AccountUniverseLoader); !hasUniverse && len(next.bindings) != 0 {
			s.revokeDepartures(next, current, nil)
		}
		s.accounts.dispatch = current
		return receivers
	}
	present := observedQuotaAccounts(before)
	ungrouped := make(map[int64]int64)
	for _, a := range all {
		if _, ok := present[a.ID]; ok {
			present[a.ID] = true
		}
		if next.byID[a.ID] != nil {
			continue
		}
		if a.Template == nil {
			if old, ok := previous[a.ID]; ok {
				current[a.ID] = old // missing input is not proof of deletion
			}
			continue
		}
		proof := next.recordUngroupedQuota(a)
		if ch := credential.ChannelOf(a.Template.CredentialType); ch != credential.ChannelStaticKey {
			if current == nil {
				current = make(map[int64]dispatchAccount)
			}
			key := accountResource(a.ID, a.Template, a.Ext)
			if key.Kind == admission.BindingResource {
				ungrouped[key.ID] = a.ID
			}
			current[a.ID] = previous[a.ID].accept(ch, proof, key, nil)
		}
	}
	if source, ok := s.loader.(AccountExtMismatchSource); ok {
		for _, bad := range source.LastAccountExtMismatches() {
			// Isolate without retiring quota or forgetting the last trusted K.
			id := bad.AccountID
			delete(present, id)
			delete(next.ungroupedQuota, id)
			delete(current, id)
			if old, ok := previous[id]; ok {
				current[id] = dispatchAccount{proof: old.proof}
			}
		}
	}
	s.revokeDepartures(next, current, ungrouped)
	s.accounts.dispatch = current
	s.stageQuotaRetirement(before, present, next)
	return receivers
}

// The old A may still be present with incomplete evidence. A positive new
// owner of B overrides that uncertainty, even if neither A has a routing leaf.
func (s *Scheduler) revokeDepartures(next *StaticView, current map[int64]dispatchAccount, ungrouped map[int64]int64) {
	for id, old := range s.accounts.dispatch {
		if old.permit == nil {
			continue
		}
		if d := current[id]; d.permit != nil {
			if d.permit != old.permit || old.bindingID == 0 {
				continue
			}
			owner := ungrouped[old.bindingID]
			if a := next.bindings[old.bindingID]; a != nil {
				owner = a.accountID
			}
			if owner == 0 || owner == id {
				continue
			}
			if ungrouped == nil && next.byID[id] == nil {
				delete(current, id)
			} else {
				current[id] = dispatchAccount{proof: d.proof}
			}
		}
		old.permit.closed.Store(true)
		if s.latch != nil {
			s.latch.Clear(id)
		}
	}
}
