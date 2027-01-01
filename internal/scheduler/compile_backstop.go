// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// The nine hints detect ordinary configuration drift. A group refresh can
// update these, but cannot certify a deletion or transfer in another group.
type compileHints struct {
	accounts    int64
	maxRev      int64
	accUpdated  int64
	groups      int64
	grpUpdated  int64
	templates   int64
	tplUpdated  int64
	memberships int64
	exts        int64
}

type compileProbeCounts struct {
	compileHints
	setRev int64
}

// stalenessQuerier supplies the §9-A1 aggregate tuple. Production wiring passes
// the repository GroupRepo; tests pass a fake. No SQL string and no DB handle
// ever cross this seam — the query lives beside LoadGroupsAccounts.
type stalenessQuerier interface {
	CompileStalenessSnapshot(ctx context.Context) (domain.CompileStaleness, error)
}

func snapshotToProbeCounts(s domain.CompileStaleness) compileProbeCounts {
	return compileProbeCounts{
		compileHints: compileHints{
			accounts:    s.Accounts,
			maxRev:      s.MaxLifecycleRevision,
			accUpdated:  s.AccountsUpdatedAtNano,
			groups:      s.Groups,
			grpUpdated:  s.GroupsUpdatedAtNano,
			templates:   s.Templates,
			tplUpdated:  s.TemplatesUpdatedAtNano,
			memberships: s.Memberships,
			exts:        s.Exts,
		},
		setRev: s.AccountSetRevision,
	}
}

// Whole describes the decision, not how fresh the underlying DB scan was.
func (s *Scheduler) publishedViewWhole() bool {
	v := s.view.Load()
	return v != nil && v.decision != nil && v.decision.whole
}

// Always sample BEFORE opening the load snapshot. A commit between the two
// reads can only cost a redundant reload. Nil (including probe failure) is
// never evidence for the initial revision zero.
func (s *Scheduler) sampleCompileProbe(ctx context.Context) *compileProbeCounts {
	if s.stalenessProbe == nil {
		return nil
	}
	c, err := s.stalenessProbe(ctx)
	if err != nil {
		s.log.Warn("compile staleness probe failed; full reload fail-safe", logx.Error(err))
		return nil
	}
	return &c
}

func (s *Scheduler) backstopTick(ctx context.Context) {
	// Read before waiting for publisher.mu; recheck the sticky obligation,
	// pending scan and published pair together under that lock.
	sample := s.sampleCompileProbe(ctx)
	if sample == nil && s.stalenessProbe != nil {
		s.recordCompileFallback("probe-error", 0, 0, 0)
	}
	s.withPublisherLock(func(reclaim *poolReclaim) {
		if sample != nil && !s.reloadRequired && s.lastHints == sample.compileHints {
			p := s.publisher
			pending := p.requireWhole && p.pending.covers(sample.setRev)
			if pending || s.publishedViewWhole() && s.view.Load().static.covers(sample.setRev) {
				if (pending || p.retryCompile) && p.canCompileLocked(p.targetLocked()) {
					s.RequestCompile()
				}
				// A late resource may have appeared after the last Accounts() read.
				// Diff against the existing universe; issue nothing when quiet.
				drained := s.accounts.hasDrained()
				if pending && !drained {
					return // don't supersede a full scan awaiting publication
				}
				if held := s.clientAccounts(); drained || s.accounts.hasDropped(held) {
					cfg := s.accounts.issue(s.accounts.universe, held, s.accounts.install)
					reclaim.config = &cfg
				}
				return
			}
		}
		if err := s.reloadLocked(ctx, reclaim, sample); err != nil {
			s.log.Warn("scheduler sync failed", logx.Error(err))
		}
	})
}
