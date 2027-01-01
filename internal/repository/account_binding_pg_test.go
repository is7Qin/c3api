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

func TestReentryInitialGroupPG(t *testing.T) {
	for _, path := range []string{"create", "transfer"} {
		for _, mode := range []string{"ungrouped", "grouped", "duplicate", "zero"} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				r, db := newPGReposShared(t), pgSharedPool(t)
				owner := seedSupplierUser(t, r, "owner@example.com").ID
				ctx := domain.WithAccountScope(t.Context(), domain.SupplierAccountScope(owner))
				tpl := seedPGTemplateOfType(t, r, "pat", credential.TypeCodexPAT)
				proxy := seedPGProxyOwned(t, r, owner, "private")
				legacy, target := seedPGGroup(t, r, "legacy"), seedPGGroup(t, r, "target")
				initial := &domain.Account{Name: "fresh", TemplateID: tpl.ID, MaxConcurrency: 11, SupplierUserID: owner,
					ProxyID: &proxy, UpstreamCostMultiplierBp: new(7200)}
				const email, subject = "item@example.com", "item"
				material := &domain.AccountExt{CredentialType: credential.TypeCodexPAT,
					CodexEmail: new(email), CodexAccountID: new(subject), CodexPATKey: new("after")}
				var previous *repository.AccountBinding
				if path == "transfer" {
					old := seedOwnedAccount(t, r, tpl.ID, owner, "old")
					seedCodexKeyExtPG(t, r, old.ID, email, subject, "before")
					require.NoError(t, r.SetAccountGroups(ctx, old.ID, []int64{legacy.ID}))
					seedReentryTombstone(t, r, old.ID)
					var err error
					previous, err = r.FindAccountExtByCodexKey(ctx, email, subject, material.CredentialType)
					require.NoError(t, err)
				} else {
					material.CodexIdentity = &domain.CodexIdentity{InstallationID: "first"}
				}
				gid := &target.ID
				if mode == "ungrouped" {
					gid = nil
				}
				switch mode {
				case "duplicate":
					// Seed the conflicting edge in this transaction, before membership is written.
					pgExec(t, db, `CREATE FUNCTION prefill_edge() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
						INSERT INTO account_groups(account_id,group_id) SELECT NEW.id,id FROM groups WHERE name='target';
						RETURN NEW; END $$;
						CREATE TRIGGER prefill AFTER INSERT ON accounts FOR EACH ROW EXECUTE FUNCTION prefill_edge()`)
				case "zero":
					pgExec(t, db, `CREATE FUNCTION skip_edge() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
						CREATE TRIGGER skip_edge BEFORE INSERT ON account_groups FOR EACH ROW EXECUTE FUNCTION skip_edge()`)
				default:
					// A transfer may update the tombstone, never the just-inserted live parent.
					pgExec(t, db, `CREATE FUNCTION reject_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
						RAISE EXCEPTION 'second write to new parent'; END $$;
						CREATE TRIGGER no_rewrite BEFORE UPDATE ON accounts FOR EACH ROW WHEN (OLD.deleted_at IS NULL)
						EXECUTE FUNCTION reject_rewrite()`)
				}
				mark := pgCount(t, db, setMarkSQL)
				var created *domain.Account
				err := r.WithAccountTx(ctx, func(tx repository.TxStore) error {
					var err error
					created, err = tx.CreateBoundAccount(ctx, initial, material, gid, previous)
					return err
				})
				if mode == "duplicate" || mode == "zero" {
					require.Error(t, err)
					require.NotErrorIs(t, err, repository.ErrConflict)
					require.Nil(t, created)
					if mode == "duplicate" {
						require.True(t, repository.IsUniqueViolation(err))
					}
					require.Equal(t, mark, pgCount(t, db, setMarkSQL))
					require.Zero(t, pgCount(t, db, `SELECT count(*) FROM accounts WHERE deleted_at IS NULL`))
					require.Zero(t, pgCount(t, db, `SELECT count(*) FROM account_groups WHERE group_id=$1`, target.ID))
					if previous == nil {
						require.Zero(t, pgCount(t, db, `SELECT count(*) FROM account_exts`))
					} else {
						require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM account_exts WHERE id=$1 AND account_id=$2 AND codex_pat_key='before'`, previous.BindingID, previous.AccountID))
						require.Equal(t, legacy.ID, pgCount(t, db, `SELECT group_id FROM account_groups WHERE account_id=$1`, previous.AccountID))
					}
					return
				}
				require.NoError(t, err)
				require.Positive(t, created.ID)
				stored, err := r.GetAccount(ctx, created.ID)
				require.NoError(t, err)
				require.Equal(t, created.CreatedAt.UnixMicro(), stored.CreatedAt.UnixMicro())
				require.Equal(t, created.UpdatedAt.UnixMicro(), stored.UpdatedAt.UnixMicro())
				for _, a := range []*domain.Account{created, stored} {
					require.Nil(t, a.DeletedAt)
					require.Equal(t, []int64{1, 1, 1}, []int64{a.LifecycleRevision, a.IdentityRevision, a.FailureEpoch})
					require.Equal(t, owner, a.SupplierUserID)
					require.Equal(t, []int64{proxy}, a.ProxyIDs())
					require.Equal(t, proxy, a.Proxy.ID)
					require.Equal(t, 7200, *a.UpstreamCostMultiplierBp)
				}
				require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM account_exts`))
				binding := pgCount(t, db, `SELECT id FROM account_exts WHERE account_id=$1 AND codex_pat_key='after'`, created.ID)
				require.Positive(t, binding)
				if previous != nil {
					require.NotEqual(t, previous.AccountID, created.ID)
					require.Equal(t, previous.BindingID, binding)
					mark++
				}
				require.Equal(t, mark, pgCount(t, db, setMarkSQL))
				if gid == nil {
					require.Zero(t, pgCount(t, db, `SELECT count(*) FROM account_groups`))
				} else {
					require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM account_groups`))
					require.Equal(t, target.ID, pgCount(t, db, `SELECT group_id FROM account_groups WHERE account_id=$1`, created.ID))
				}
			})
		}
	}
}

func TestReentryInitialGroupDeleteRacePG(t *testing.T) {
	for _, order := range []string{"delete_first", "transfer_first"} {
		t.Run(order, func(t *testing.T) {
			r, db := newPGReposShared(t), pgSharedPool(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			a, material := seedCodexAccountWithExt(t, r, "old")
			seedReentryTombstone(t, r, a.ID)
			previous, err := r.FindAccountExtByCodexKey(ctx, *material.CodexEmail, *material.CodexAccountID, material.CredentialType)
			require.NoError(t, err)
			material.AccountID = 0
			g := seedPGGroup(t, r, "target")
			transfer := func(tx *repository.Repository) error {
				_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: "new", TemplateID: a.TemplateID, MaxConcurrency: 8}, material, &g.ID, previous)
				return err
			}
			remove := func(tx *repository.Repository) error { return tx.DeleteGroup(ctx, g.ID) }
			if order == "delete_first" {
				require.ErrorIs(t, contendAccountWrites(t, ctx, r, remove, transfer, false, nil), repository.ErrStaleRevision)
				require.Zero(t, pgCount(t, db, setMarkSQL))
				require.Zero(t, pgCount(t, db, `SELECT count(*) FROM account_groups`))
				require.Equal(t, a.ID, pgCount(t, db, `SELECT account_id FROM account_exts WHERE id=$1`, previous.BindingID))
			} else {
				require.NoError(t, contendAccountWrites(t, ctx, r, transfer, remove, false, nil))
				require.Equal(t, int64(1), pgCount(t, db, setMarkSQL))
				id := pgCount(t, db, `SELECT account_id FROM account_exts WHERE id=$1`, previous.BindingID)
				require.NotEqual(t, a.ID, id)
				require.Equal(t, g.ID, pgCount(t, db, `SELECT group_id FROM account_groups WHERE account_id=$1`, id))
			}
			require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM groups WHERE id=$1 AND deleted_at IS NOT NULL`, g.ID))
		})
	}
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
