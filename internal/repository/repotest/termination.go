// SPDX-License-Identifier: AGPL-3.0-or-later

package repotest

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
)

// The in-memory stores have no quota reader. Share the scoped observations
// and terminal state transition; leave the lock and transaction to each store.
func ReadTerminations[T any](ctx context.Context, accs map[int64]*domain.Account, exts map[int64]*domain.AccountExt, ids []int64, project func(Binding, int64) T) ([]T, error) {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	out := make([]T, 0, len(ids))
	for _, id := range ids {
		a := accs[id]
		if a == nil || a.DeletedAt != nil || !domain.AccountScopeFrom(ctx).MatchesOwner(a.SupplierUserID) {
			return nil, fmt.Errorf("%w: id=%d missing", storeerr.ErrNotFound, id)
		}
		b := Binding{BindingVersion: BindingVersion{AccountID: id, SupplierUserID: a.SupplierUserID, LifecycleRevision: a.LifecycleRevision}, Enabled: a.Enabled, Failed: a.FailedAt != nil}
		if e := exts[id]; e != nil {
			b.BindingID, b.CredentialType = e.BindingID, e.CredentialType
		}
		if a.FailureSource != nil {
			b.FailureSource = *a.FailureSource
		}
		out = append(out, project(b, a.TemplateID))
	}
	return out, nil
}

func TerminateAccounts[T comparable](ctx context.Context, tx BindingTx, rows []T, id func(T) int64, project func(Binding, int64) T) error {
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = id(row)
	}
	seen, err := ReadTerminations(ctx, tx.Accounts, tx.Exts, ids, project)
	if err != nil || !slices.Equal(seen, rows) {
		return storeerr.ErrStaleRevision
	}
	at := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	for _, id := range ids {
		a := tx.Accounts[id]
		a.DeletedAt = &at
		a.LifecycleRevision++
		if len(a.ProxyIDs()) > 0 {
			if e := tx.Exts[id]; e != nil && e.CredentialType == credential.TypeBPS && a.BPSAuthEpoch == 0 {
				a.BPSAuthEpoch = a.IdentityRevision
			}
			a.IdentityRevision++
			_ = a.SetProxyIDs(nil)
		}
		delete(tx.Membership, id)
	}
	return nil
}
