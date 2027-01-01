// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"reflect"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// Only a Responses template can own a binding. Legacy extension rows on
// static templates do not change the ordinary account's resource.
func accountResource(accountID int64, tpl *domain.Template, ext *domain.AccountExt) admission.ResourceKey {
	if ext != nil && ext.BindingID != 0 && tpl != nil && credential.ChannelOf(tpl.CredentialType) != credential.ChannelStaticKey {
		return admission.ResourceKey{ID: ext.BindingID, Kind: admission.BindingResource}
	}
	return admission.ResourceKey{ID: accountID}
}

// A template can be shared by thousands of accounts. Compare each distinct
// pair of loaded projections once per build; equal pointers are already proof.
type templateComparisons map[[2]*domain.Template]bool

func (seen templateComparisons) equal(a, b *domain.Template) bool {
	if a == b {
		return true
	}
	pair := [2]*domain.Template{a, b}
	if equal, ok := seen[pair]; ok {
		return equal
	}
	equal := reflect.DeepEqual(a, b)
	seen[pair] = equal
	return equal
}

// Ignore the diagnostic row marker, including when an otherwise identical
// credential was rewritten. Compare the actual loaded facts, not just K/E.
func sameAccountInput(left, right *domain.Account) bool {
	if left == right {
		return true
	}
	if left.Ext == right.Ext || left.Ext == nil || right.Ext == nil {
		return reflect.DeepEqual(left, right)
	}
	a, b := *left, *right
	x, y := *a.Ext, *b.Ext
	x.SnapshotRowXID, y.SnapshotRowXID = 0, 0
	a.Ext, b.Ext = &x, &y
	return reflect.DeepEqual(&a, &b)
}

// A batch contains independent read snapshots. Check them before folding any
// step (even an apparently unrelated one can update shared runtime or pools).
// The authoritative load checks the universe too, but can supersede the old
// ownership: only an incremental load must agree with the working root.
func (s *Scheduler) consistentAccountInputs(base *StaticView, groups map[int64][]*domain.Account, all []*domain.Account) bool {
	owners := make(map[int64]int64)
	accounts := make(map[int64]*domain.Account)
	templates := make(map[int64]*domain.Template)
	compared := make(templateComparisons)
	check := func(rows []*domain.Account, membership bool) bool {
		for _, a := range rows {
			if a == nil || a.ID <= 0 {
				return false
			}
			// Full scans share the very same account pointers; only
			// independent snapshots need a value check.
			if old := accounts[a.ID]; old != nil {
				if !sameAccountInput(old, a) {
					return false
				}
				continue
			}
			if membership && all != nil { // missing from the authoritative universe
				return false
			}
			key := accountResource(a.ID, a.Template, a.Ext)
			if old, ok := base.Account(a.ID); ok && old.capacity.key != key {
				return false
			}
			if key.Kind == admission.BindingResource {
				if key.ID <= 0 || (a.Ext.AccountID != 0 && a.Ext.AccountID != a.ID) {
					return false
				}
				if owner := base.capacityReceiver(key); owner != nil && owner.accountID != a.ID {
					return false
				}
				if owner, ok := owners[key.ID]; ok && owner != a.ID {
					return false
				}
				owners[key.ID] = a.ID
			}
			accounts[a.ID] = a
			if tpl := a.Template; tpl != nil && tpl.ID > 0 {
				if a.TemplateID != 0 && a.TemplateID != tpl.ID {
					return false
				}
				if old := templates[tpl.ID]; old != nil && !compared.equal(old, tpl) {
					return false
				}
				templates[tpl.ID] = tpl
			}
		}
		return true
	}
	if !check(all, false) {
		return false
	}
	for _, rows := range groups {
		if !check(rows, true) {
			return false
		}
	}
	if base == nil {
		return true
	}
	// An accepted account can outlive its last routing edge. Check the batch's
	// positive facts once, including a returning A on a different resource.
	for id, old := range s.accounts.dispatch {
		if old.bindingID == 0 {
			continue
		}
		if owner := owners[old.bindingID]; owner != id && (owner != 0 || accounts[id] != nil) {
			return false
		}
	}
	// Only accounts present in the input replace all their old leaves.
	// A surviving edge must not keep a conflicting template. Losing the
	// last edge needs an authoritative load *before* any shared writes.
	_, hasUniverse := s.loader.(AccountUniverseLoader)
	for id, fact := range base.facts {
		if accounts[id] != nil {
			continue
		}
		retained := false
		for _, gid := range fact.static.groupIDs {
			if _, loaded := groups[gid]; !loaded {
				retained = true
				break
			}
		}
		if !retained {
			if hasUniverse {
				return false
			}
			continue
		}
		if next := templates[fact.templateID]; next != nil && !compared.equal(fact.static.tpl, next) {
			return false
		}
	}
	return true
}

// capacityReceiver resolves only current leaves. Draining capacity has no
// account policy and is not a receiver for wake hints.
func (sv *StaticView) capacityReceiver(key admission.ResourceKey) *accountSnapshot {
	if sv == nil || key.ID <= 0 {
		return nil
	}
	if key.Kind == admission.BindingResource {
		return sv.bindings[key.ID]
	}
	if a := sv.byID[key.ID]; a != nil && a.capacity.key == key {
		return a
	}
	return nil
}

func (sv *StaticView) bindingCapacity(id int64) *accountCapacity {
	if sv == nil {
		return nil
	}
	if a := sv.bindings[id]; a != nil {
		return a.capacity
	}
	return sv.draining[id]
}

// Under publisher.mu, before staging. Only a freshly built leaf can need
// rebinding: a reused leaf already has the working root's resource. Never
// borrow runtime, routes or pools from an older publication.
func (sv *StaticView) handoffBindings(pending *StaticView, current *RoutingView) {
	if current == nil || current.static == nil {
		return
	}
	published := current.static
	for id, a := range sv.bindings {
		capacity := pending.bindingCapacity(id)
		if capacity == nil {
			capacity = published.bindingCapacity(id)
		}
		if capacity != nil && capacity != a.capacity {
			a.capacity = capacity
		}
	}
	// A pending root cannot originate a reservation. Retain departures
	// relative to the published root for one handoff even when idle: its
	// final CAS may still arrive before the next paired publication.
	keep := func(id int64, c *accountCapacity) {
		if sv.draining == nil {
			sv.draining = make(map[int64]*accountCapacity)
		}
		sv.draining[id] = c
	}
	for id, a := range published.bindings {
		if sv.bindings[id] == nil {
			keep(id, a.capacity)
		}
	}
	for id, c := range published.draining {
		if sv.bindings[id] == nil && (c.concurrency.Load() > 0 || c.availability.Pending()) {
			keep(id, c)
		}
	}
}
