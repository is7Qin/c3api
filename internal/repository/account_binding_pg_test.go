// SPDX-License-Identifier: AGPL-3.0-or-later

package repository_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// Keep the revision fixed by each existing test, even when deliberately stale.
func reimportLivePG(t *testing.T, ctx context.Context, r *repository.Repository, material *domain.AccountExt, revision int64) error {
	t.Helper()
	seen, err := r.FindAccountExtByCodexKey(t.Context(), *material.CodexEmail, *material.CodexAccountID, material.CredentialType)
	require.NoError(t, err)
	require.Equal(t, material.AccountID, seen.AccountID)
	seen.LifecycleRevision = revision
	return r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		return tx.AdminReimportAccountExtCAS(ctx, material, seen.BindingVersion)
	})
}

func TestReentryBindingCommandPG(t *testing.T) {
	ctx := t.Context()
	r := newPGReposShared(t)
	a, e := seedCodexAccountWithExt(t, r, "bound")
	b, err := r.FindAccountExtByCodexKey(ctx, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
	require.NoError(t, err)
	initial := &domain.Account{TemplateID: a.TemplateID, Name: "new", MaxConcurrency: 25}
	material := *e
	material.AccountID = 0
	_, err = r.CreateBoundAccount(ctx, initial, &material, nil, nil)
	require.ErrorIs(t, err, repository.ErrInvalidInput)
	require.ErrorIs(t, r.AdminReimportAccountExtCAS(ctx, e, b.BindingVersion), repository.ErrInvalidInput)
	require.ErrorIs(t, r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.CreateBoundAccount(ctx, initial, &material, nil, b)
		return err
	}), repository.ErrStaleRevision)
	require.NoError(t, r.DeleteAccount(ctx, a.ID))
	b, err = r.FindAccountExtByCodexKey(ctx, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
	require.NoError(t, err)
	for _, id := range []bool{false, true} {
		a0, m0 := *initial, material
		if id {
			a0.ID = a.ID
		} else {
			m0.AccountID = a.ID
		}
		require.ErrorIs(t, r.WithAccountTx(ctx, func(tx repository.TxStore) error {
			_, err := tx.CreateBoundAccount(ctx, &a0, &m0, nil, b)
			return err
		}), repository.ErrInvalidInput)
	}
	// A transfer may not seed a new identity from the retired account's history.
	carried := *initial
	carried.LifecycleRevision, carried.IdentityRevision, carried.FailureEpoch = 6, 4, 2
	carried.FailureSource = new("rule")
	require.ErrorIs(t, r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.CreateBoundAccount(ctx, &carried, &material, nil, b)
		return err
	}), repository.ErrInvalidInput)
	// A callback failure resembling a lost receipt must actually roll back.
	err = r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		_, err := tx.CreateBoundAccount(ctx, initial, &material, nil, b)
		if err != nil {
			return err
		}
		return io.ErrUnexpectedEOF
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	var lost *repository.UnconfirmedAccountCommit
	require.False(t, errors.As(err, &lost))
	still, err := r.FindAccountExtByCodexKey(ctx, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
	require.NoError(t, err)
	require.Equal(t, b, still)
	require.Zero(t, initial.ID)
	require.Zero(t, material.AccountID)
}

func TestReentryOldRotationTransferPG(t *testing.T) {
	for _, order := range []string{"rotation_first", "transfer_first"} {
		t.Run(order, func(t *testing.T) {
			r, monitor := newPGReposShared(t), pgSharedConn(t)
			a, ext := seedCodexAccountWithExt(t, r, "source")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			var wg sync.WaitGroup
			defer wg.Wait()
			defer cancel()
			require.NoError(t, r.DeleteAccount(ctx, a.ID))
			old, err := r.GetAccount(ctx, a.ID)
			require.NoError(t, err)
			require.NotNil(t, old.DeletedAt)
			lookup := func() *repository.AccountBinding {
				t.Helper()
				b, err := r.FindAccountExtByCodexKey(ctx, *ext.CodexEmail, *ext.CodexAccountID, ext.CredentialType)
				require.NoError(t, err)
				return b
			}
			seen := lookup()
			require.Equal(t, a.ID, seen.AccountID)
			require.Equal(t, old.DeletedAt, seen.DeletedAt)
			const watermark = `SELECT revision FROM account_set_watermark WHERE id=1`
			var before, after int64
			require.NoError(t, monitor.QueryRow(ctx, watermark).Scan(&before))

			write := rotationWrite(a.ID, old.IdentityRevision, *ext.CodexOAuthToken, "rotated", "rotated-refresh", nil)
			rotate := func(tx repository.TxStore) error {
				// Use the real transaction's store without widening the production command interface.
				return tx.(*repository.Repository).AccountExts.WriteOAuthRotationCAS(ctx, write)
			}
			material := &domain.AccountExt{CredentialType: ext.CredentialType, CodexEmail: ext.CodexEmail, CodexAccountID: ext.CodexAccountID,
				CodexOAuthToken: new("fresh"), CodexOAuthRefreshToken: new("fresh-refresh")}
			transfer := func(tx repository.TxStore) error {
				_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: "new", TemplateID: a.TemplateID, MaxConcurrency: 25}, material, nil, seen)
				return err
			}
			first, second := transfer, rotate
			if order == "rotation_first" {
				first, second = rotate, transfer
			}
			done := make(chan error, 1)
			err = r.WithAccountTx(ctx, func(tx repository.TxStore) error {
				if err := first(tx); err != nil {
					return err
				}
				if order == "rotation_first" {
					rotated, err := tx.(*repository.Repository).AccountExts.GetAccountExt(ctx, a.ID)
					require.NoError(t, err)
					require.True(t, *rotated.CodexOAuthToken == write.AccessToken && *rotated.CodexOAuthRefreshToken == write.RefreshToken)
				}
				wg.Go(func() { done <- r.WithAccountTx(ctx, second) })
				if err := pgtest.WaitForBlockedWriter(ctx, monitor); err != nil {
					return err
				}
				// Only these two writers use this clone. The observer must still see the old binding.
				var unchanged bool
				require.NoError(t, monitor.QueryRow(ctx, `SELECT revision=$1 AND EXISTS(
					SELECT FROM account_exts WHERE id=$2 AND account_id=$3 AND codex_oauth_token=$4
				) FROM account_set_watermark WHERE id=1`, before, seen.BindingID, a.ID, write.ExpectedAccessToken).Scan(&unchanged))
				require.True(t, unchanged)
				t.Log("PostgreSQL blocked the second writer before commit; old binding and watermark still visible")
				return nil
			})
			require.NoError(t, err)
			select {
			case err = <-done:
				if order == "rotation_first" {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, repository.ErrStaleIdentityRevision)
				}
			case <-ctx.Done():
				t.Fatal("waiting writer did not finish after commit")
			}
			fresh := lookup()
			require.Equal(t, seen.BindingID, fresh.BindingID)
			require.NotEqual(t, a.ID, fresh.AccountID)
			require.Nil(t, fresh.DeletedAt)
			got, err := r.GetOwnedAccountExt(ctx, fresh.AccountID)
			require.NoError(t, err)
			require.True(t, *got.CodexOAuthToken == "fresh" && *got.CodexOAuthRefreshToken == "fresh-refresh")
			_, err = r.AccountExts.GetAccountExt(ctx, a.ID)
			require.ErrorIs(t, err, repository.ErrNotFound)
			retired, err := r.GetAccount(ctx, a.ID)
			require.NoError(t, err)
			require.Equal(t, old.DeletedAt, retired.DeletedAt)
			require.Equal(t, old.LifecycleRevision+1, retired.LifecycleRevision)
			require.Equal(t, old.IdentityRevision+1, retired.IdentityRevision)
			require.Equal(t, old.FailureEpoch, retired.FailureEpoch)
			require.NoError(t, monitor.QueryRow(ctx, watermark).Scan(&after))
			require.Equal(t, before+1, after)
		})
	}
}

// Two independent transfers share no business rows. The second may complete
// only after the first commits (or rolls back) its account-set witness.
func TestReentryBindingWatermarkPG(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		name := "commit"
		if rollback {
			name = "rollback"
		}
		t.Run(name, func(t *testing.T) {
			r, monitor := newPGReposShared(t), pgSharedConn(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			prepare := func(label string) func(repository.TxStore) error {
				tpl := seedPGTemplateOfType(t, r, label, credential.TypeCodexPAT)
				a := seedPGAccount(t, r, tpl.ID, label)
				seedCodexKeyExtPG(t, r, a.ID, "item@example.com", label, "before")
				require.NoError(t, r.DeleteAccount(ctx, a.ID))
				b, err := r.FindAccountExtByCodexKey(ctx, "item@example.com", label, credential.TypeCodexPAT)
				require.NoError(t, err)
				return func(tx repository.TxStore) error {
					_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: label, TemplateID: tpl.ID, MaxConcurrency: 25}, &domain.AccountExt{CredentialType: credential.TypeCodexPAT, CodexEmail: new("item@example.com"), CodexAccountID: &label, CodexPATKey: new("after")}, nil, b)
					return err
				}
			}
			first, second := prepare("left"), prepare("right")
			mark := func() int64 {
				var rev int64
				require.NoError(t, monitor.QueryRow(ctx, `SELECT revision FROM account_set_watermark WHERE id=1`).Scan(&rev))
				return rev
			}
			before := mark()
			done := make(chan error, 1)
			err := r.WithAccountTx(ctx, func(tx repository.TxStore) error {
				if err := first(tx); err != nil {
					return err
				}
				go func() { done <- r.WithAccountTx(ctx, second) }()
				if err := pgtest.WaitForBlockedWriter(ctx, monitor); err != nil {
					return err
				}
				require.Equal(t, before, mark())
				if rollback {
					return io.ErrUnexpectedEOF
				}
				return nil
			})
			want := before + 2
			if rollback {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				want--
			} else {
				require.NoError(t, err)
			}
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("second transfer blocked")
			}
			require.Equal(t, want, mark())
		})
	}
}
