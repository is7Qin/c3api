// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identityfence"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/rulepersist"
)

func TestCandidateFingerprintProducerMatchesSelectionAndFailureEvent(t *testing.T) {
	// codex 类型的政策行不含 chat（写面同样拒绝），用 responses 构造合法候选。
	tpl := tpl(10, domain.FormatOpenAIResponses, []string{"m"})
	tpl.CredentialType = credential.TypeCodexOAuth
	a := acc(1, tpl, 4)
	a.Ext = &domain.AccountExt{
		AccountID: 1, CredentialType: credential.TypeCodexOAuth,
		CodexIdentity:  &domain.CodexIdentity{InstallationID: "i"},
		CodexAccountID: new("ca"),
	}
	s := newTestScheduler(t, []*domain.Account{a})

	want, err := candidateFingerprint(a)
	require.NoError(t, err)
	sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	require.Equal(t, want, sel.CandidateFingerprint)

	ev := s.failureEvent(sel.AccountID, rule.Kind5xx, "boom")
	require.Equal(t, want, ev.CandidateFingerprint)
	sel.Handle.Release()
}

func TestRulePersistRejectsStaleOrMismatchedFailureIdentity(t *testing.T) {
	a := acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)
	a.IdentityRevision = 1
	store := &failurePersistStore{account: a}
	fp, err := candidateFingerprint(a)
	require.NoError(t, err)
	persist := rulepersist.NewRulePersistFunc(store, latch.NewLatchStore(), nil, nil)

	for _, tc := range []struct {
		name  string
		event rule.Event
		want  error
	}{
		// 每条事件都带 E（= 2）：缺 E 的那一档单列在下面，否则本表会被 E 的预检提前吞掉。
		{name: "missing identity", event: rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, ExpectedFailureEpoch: 2}, want: identityfence.ErrMissingCandidateFingerprint},
		{name: "mismatched identity", event: rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, ExpectedFailureEpoch: 2, CandidateFingerprint: fp + "x"}, want: identityfence.ErrCandidateFingerprintMismatch},
		{name: "missing expected identity revision", event: rule.Event{AccountID: 1, ExpectedFailureEpoch: 2, CandidateFingerprint: fp}, want: identityfence.ErrMissingExpectedRevision},
		// E 与 K 同级 fail-closed（spec 2026-11-28 §4.7）：缺 E ⇒ 分类同"缺 K"。
		{name: "missing expected failure epoch", event: rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, CandidateFingerprint: fp}, want: identityfence.ErrMissingExpectedRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := persist(context.Background(), rule.PersistItem{Event: tc.event, Then: domain.RuleThen{FailAccount: true}})
			require.Error(t, err)
			require.True(t, errors.Is(err, tc.want))
			require.Equal(t, 0, store.failCalls)
		})
	}
}

// 陈旧 K 由 CAS guard 判定——rule_persist.go 的预检已删除（它与 CAS 重复，
// 且读 C 而非 K，只可能与 CAS 分歧）。本用例证明 persist 函数**传播** CAS 的
// 陈旧判定（不吞掉），并在「陈旧 K + 已推进的新 K」时清掉陈旧锁存。
func TestRulePersistPropagatesStaleIdentityFromCAS(t *testing.T) {
	a := acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)
	a.IdentityRevision = 3 // 身份已推进到 3
	store := &failurePersistStore{account: a, casErr: repository.ErrStaleIdentityRevision}
	fp, err := candidateFingerprint(a)
	require.NoError(t, err)
	ls := latch.NewLatchStore()
	require.True(t, ls.TryAcquire(1, fp, 1))

	persist := rulepersist.NewRulePersistFunc(store, ls, nil, nil)
	err = persist(context.Background(), rule.PersistItem{
		Event: rule.Event{AccountID: 1, ExpectedIdentityRevision: 1, ExpectedFailureEpoch: 2, CandidateFingerprint: fp, ErrorMessage: "boom"},
		Then:  domain.RuleThen{FailAccount: true},
	})
	require.Error(t, err)
	require.True(t, errors.Is(err, repository.ErrStaleIdentityRevision), "persist must propagate the CAS staleness verdict")
	require.Equal(t, 1, store.failCalls, "the CAS must have been attempted")
	require.False(t, ls.IsLatched(1, fp, 0), "stale K with an advanced fresh K must clear the stale latch")
}

type failurePersistStore struct {
	account   *domain.Account
	failCalls int
	casErr    error
}

func (s *failurePersistStore) GetAccount(context.Context, int64) (*domain.Account, error) {
	return s.account, nil
}
func (s *failurePersistStore) GetAccountGroups(context.Context, int64) ([]int64, error) {
	return nil, nil
}
func (s *failurePersistStore) FailAccountCAS(context.Context, int64, int64, int64, string, time.Time, string) error {
	s.failCalls++
	return s.casErr
}
