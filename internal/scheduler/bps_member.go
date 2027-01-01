// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"sync/atomic"

	"github.com/is7qin/c3api/internal/domain"
)

// Neither dispatch authority nor capacity: one count per reservation and per
// Prepared. Never keep a leaf, config, client or credential via this handle.
type bpsMember struct {
	closed atomic.Bool
	refs   atomic.Int64
}

func (m *bpsMember) Closed() bool { return m.closed.Load() }
func (m *bpsMember) Retain()      { m.refs.Add(1) }
func (m *bpsMember) Release()     { m.refs.Add(-1) }

// Called before building a grouped leaf or issuing an ungrouped directive.
// Only the last accepted universe can supply a continuous member.
func (r *accountRuntime) memberFor(id int64, eg *accountEgress) *bpsMember {
	if !r.managedBPS || !eg.bps || !eg.primaryOK {
		return nil
	}
	old := r.universe[id]
	if old.member != nil && old.identityRevision == eg.identityRevision && old.failureEpoch == eg.failureEpoch &&
		old.bpsAuthEpoch == eg.bpsAuthEpoch && eg.sameClients(old) {
		return old.member
	}
	return new(bpsMember)
}

// Close before inspecting refs. A late provisional reservation can no longer
// pass confirmation; all earlier successful ones are already counted.
func (r *accountRuntime) closeMember(eg accountEgress) {
	eg.member.closed.Store(true)
	if r.draining == nil {
		r.draining = make(map[*bpsMember][]domain.RetainedEgress)
	}
	r.draining[eg.member] = eg.keep
}

func (r *accountRuntime) hasDrained() bool {
	for m, keep := range r.draining {
		if keep == nil || m.refs.Load() == 0 {
			return true
		}
	}
	return false
}

// A nil keep marks a point of no return. Carry retirement until the latest
// batch is acknowledged, even if an older apply is stalled or superseded.
func (r *accountRuntime) retireDrained(batch *domain.ResourceBatch) {
	for m, keep := range r.draining {
		if keep == nil || m.refs.Load() == 0 {
			r.draining[m] = nil
			batch.RetireMembers = append(batch.RetireMembers, m)
		}
	}
}
