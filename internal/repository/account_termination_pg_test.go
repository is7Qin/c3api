// SPDX-License-Identifier: AGPL-3.0-or-later

package repository_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

const setMarkSQL = `SELECT revision FROM account_set_watermark WHERE id=1`
const memberCountSQL = `SELECT count(*) FROM account_groups WHERE account_id=$1`

func TestReentryTerminatePG(t *testing.T) {
	t.Run("single hidden tail and soft-deleted group", func(t *testing.T) {
		r, db := newPGReposShared(t), pgSharedPool(t)
		ctx := t.Context()
		u := seedSupplierUser(t, r, "owner@example.invalid")
		tpl := seedPGTemplateOfType(t, r, "bps", credential.TypeBPS)
		g, h := seedPGGroup(t, r, "live"), seedPGGroup(t, r, "retired")
		first, tail := seedPGProxyOwned(t, r, u.ID, "own"), seedPGProxyNamed(t, r, "hidden")
		var a *domain.Account
		require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
			var err error
			a, err = tx.CreateAccount(ctx, &domain.Account{Name: "bound", TemplateID: tpl.ID, Enabled: true, SupplierUserID: u.ID,
				MaxConcurrency: 8, ProxyID: &first, AdditionalProxyIDs: []int64{tail}})
			return err
		}))
		other := seedPGAccount(t, r, seedPGTemplate(t, r).ID, "untouched")
		require.NoError(t, r.SetAccountGroups(ctx, a.ID, []int64{g.ID, h.ID}))
		require.NoError(t, r.SetAccountGroups(ctx, other.ID, []int64{h.ID}))
		require.NoError(t, r.DeleteGroup(ctx, h.ID))
		require.NoError(t, r.DeleteTemplate(ctx, tpl.ID))
		require.Equal(t, int64(2), pgCount(t, db, memberCountSQL, a.ID))
		before := r.Client.Account.GetX(ctx, a.ID)
		require.NoError(t, r.Accounts.DeleteAccount(scopeCtx(u.ID), a.ID))
		gone := r.Client.Account.GetX(ctx, a.ID)
		require.NotNil(t, gone.DeletedAt)
		require.Zero(t, pgCount(t, db, memberCountSQL, a.ID))
		require.Equal(t, int64(1), pgCount(t, db, memberCountSQL, other.ID))
		require.Nil(t, gone.ProxyID)
		require.Empty(t, gone.AdditionalProxyIds)
		require.Equal(t, before.LifecycleRevision+1, gone.LifecycleRevision)
		require.Equal(t, before.IdentityRevision+1, gone.IdentityRevision)
		require.Equal(t, before.FailureEpoch, gone.FailureEpoch)
		require.Equal(t, &before.IdentityRevision, gone.BpsAuthEpoch)
		require.True(t, gone.Enabled)
		require.Equal(t, int64(1), pgCount(t, db, setMarkSQL))
	})
	t.Run("batch including ungrouped and frozen BPS", func(t *testing.T) {
		r, db := newPGReposShared(t), pgSharedPool(t)
		ctx := t.Context()
		bps, _ := seedBPSProxyAccount(t, r)
		bindProxy(t, r, bps, seedPGProxyNamed(t, r, "first"))
		bound := r.Client.Account.GetX(ctx, bps)
		require.Equal(t, new(int64(7)), bound.BpsAuthEpoch)
		a := seedPGAccount(t, r, seedPGTemplate(t, r).ID, "plain")
		mark := pgCount(t, db, setMarkSQL)
		require.NoError(t, r.DeleteAccountsBatch(ctx, []int64{a.ID, bps}))
		require.Equal(t, mark+1, pgCount(t, db, setMarkSQL))
		gone := r.Client.Account.GetX(ctx, bps)
		require.NotNil(t, gone.DeletedAt)
		require.Nil(t, gone.ProxyID)
		require.Empty(t, gone.AdditionalProxyIds)
		require.Equal(t, bound.BpsAuthEpoch, gone.BpsAuthEpoch)
		require.Equal(t, bound.LifecycleRevision+1, gone.LifecycleRevision)
		require.Equal(t, bound.IdentityRevision+1, gone.IdentityRevision)
		require.Equal(t, bound.FailureEpoch, gone.FailureEpoch)
		require.Zero(t, pgCount(t, db, memberCountSQL, bps))
		plain := r.Client.Account.GetX(ctx, a.ID)
		require.NotNil(t, plain.DeletedAt)
		require.Equal(t, a.LifecycleRevision+1, plain.LifecycleRevision)
		require.Equal(t, a.IdentityRevision, plain.IdentityRevision)
		require.False(t, plain.QuotaUnblockedAtDelete || gone.QuotaUnblockedAtDelete)
	})
	t.Run("proof cannot cross a scope boundary", func(t *testing.T) {
		r := newPGReposShared(t)
		ctx := t.Context()
		u := seedSupplierUser(t, r, "supplier@example.invalid")
		tpl := seedPGTemplateOfType(t, r, "pat", credential.TypeCodexPAT)
		a := seedOwnedAccount(t, r, tpl.ID, u.ID, "owned")
		seedCodexKeyExtPG(t, r, a.ID, "test@example.invalid", "pat", "fixture")
		seen, err := r.ReadAccountTerminations(scopeCtx(u.ID), []int64{a.ID})
		require.NoError(t, err)
		require.NotEmpty(t, seen[0].QuotaKey.Fingerprint)
		err = r.WithAccountTx(ctx, func(tx repository.TxStore) error {
			return tx.TerminateAccounts(ctx, seen, map[domain.DeletionQuotaKey]bool{seen[0].QuotaKey: true})
		})
		require.ErrorIs(t, err, repository.ErrStaleRevision)
		require.Nil(t, r.Client.Account.GetX(ctx, a.ID).DeletedAt)
	})
	t.Run("no proof and no repeat", func(t *testing.T) {
		r := newPGReposShared(t)
		ctx := t.Context()
		a, _ := seedCodexAccountWithExt(t, r, "bound")
		require.NoError(t, r.DeleteAccount(ctx, a.ID))
		gone := r.Client.Account.GetX(ctx, a.ID)
		require.Equal(t, a.LifecycleRevision+1, gone.LifecycleRevision)
		require.Equal(t, a.IdentityRevision, gone.IdentityRevision)
		require.False(t, gone.QuotaUnblockedAtDelete)
		require.ErrorIs(t, r.DeleteAccount(ctx, a.ID), repository.ErrNotFound)
		require.Equal(t, gone.DeletedAt, r.Client.Account.GetX(ctx, a.ID).DeletedAt)
	})
}

func TestReentryTerminateQuotaPG(t *testing.T) {
	r, db := newPGReposShared(t), pgSharedPool(t)
	ctx := t.Context()
	a, _ := seedCodexAccountWithExt(t, r, "oauth")
	bindProxy(t, r, a.ID, seedPGProxyNamed(t, r, "first"))
	pat := seedPGTemplateOfType(t, r, "pat", credential.TypeCodexPAT)
	_, _, err := r.UpsertTemplateExt(ctx, &domain.TemplateExt{TemplateID: pat.ID, CredentialType: credential.TypeCodexPAT, StripImageTools: new(true)}, func(*domain.TemplateExt) (bool, error) { return false, nil })
	require.NoError(t, err)
	p := seedPGAccount(t, r, pat.ID, "pat")
	seedCodexKeyExtPG(t, r, p.ID, "test@example.invalid", "pat", "fixture")
	at := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	require.NoError(t, r.FailAccountCAS(ctx, p.ID, p.IdentityRevision, p.FailureEpoch, domain.FailureSourceRule, at, "fixture"))
	g := seedPGGroup(t, r, "eligible")
	require.NoError(t, r.SetAccountGroups(ctx, a.ID, []int64{g.ID}))
	require.NoError(t, r.SetAccountGroups(ctx, p.ID, []int64{g.ID}))
	unverified := []int64{seedPGAccount(t, r, pat.ID, "missing").ID}
	for _, broken := range []string{"disabled", "sdk", "no-key", "bad-installation", "stale-proof"} {
		row := seedPGAccount(t, r, pat.ID, broken)
		seedCodexKeyExtPG(t, r, row.ID, "test@example.invalid", broken, "fixture")
		switch broken {
		case "disabled":
			_, err := r.UpdateAccountsBatch(ctx, []int64{row.ID}, repository.AccountPatch{Enabled: new(false)})
			require.NoError(t, err)
		case "sdk":
			require.NoError(t, r.FailAccountCAS(ctx, row.ID, row.IdentityRevision, row.FailureEpoch, domain.FailureSourceSDK, at, "fixture"))
		case "no-key":
			pgExec(t, db, `UPDATE account_exts SET codex_pat_key=NULL WHERE account_id=$1`, row.ID)
		case "bad-installation":
			pgExec(t, db, `UPDATE account_exts SET codex_identity='{"installation_id":12}' WHERE account_id=$1`, row.ID)
		}
		unverified = append(unverified, row.ID)
	}
	// Compare against the independently loaded scheduling view (including
	// template_ext), not the admin detail projection which omits the strip bit.
	group, err := r.Groups.LoadGroupAccounts(ctx, g.ID)
	require.NoError(t, err)
	require.Len(t, group, 2)
	approved := map[domain.DeletionQuotaKey]bool{{}: true}
	for _, item := range group {
		fp, err := domain.AccountCandidateFingerprint(item)
		require.NoError(t, err)
		approved[domain.DeletionQuotaKey{AccountID: item.ID, Fingerprint: domain.CandidateFPHex(fp), IdentityRevision: item.IdentityRevision, FailureEpoch: item.FailureEpoch}] = true
	}
	ids := append([]int64{p.ID, a.ID}, unverified...)
	seen, err := r.ReadAccountTerminations(ctx, ids)
	require.NoError(t, err)
	require.Len(t, seen, len(ids))
	for _, row := range seen {
		switch row.AccountID {
		case a.ID, p.ID:
			require.NotEmpty(t, row.QuotaKey.Fingerprint)
			require.True(t, approved[row.QuotaKey])
		case unverified[len(unverified)-1]:
			stale := row.QuotaKey
			require.NotEmpty(t, stale.Fingerprint)
			stale.IdentityRevision++
			approved[stale] = true
		default:
			require.Empty(t, row.QuotaKey.Fingerprint)
		}
	}
	require.ErrorIs(t, r.TerminateAccounts(ctx, seen, approved), repository.ErrInvalidInput)
	before := r.Client.Account.GetX(ctx, a.ID)
	terminate := func(tx repository.TxStore) error { return tx.TerminateAccounts(ctx, seen, approved) }
	// Removal must also roll back if the final witness is unavailable.
	pgExec(t, db, `DELETE FROM account_set_watermark`)
	require.Error(t, r.WithAccountTx(ctx, terminate))
	require.Equal(t, before.ProxyID, r.Client.Account.GetX(ctx, a.ID).ProxyID)
	require.Equal(t, int64(1), pgCount(t, db, memberCountSQL, a.ID))
	require.Zero(t, pgCount(t, db, `SELECT count(*) FROM accounts WHERE deleted_at IS NOT NULL OR quota_unblocked_at_delete`))
	pgExec(t, db, `INSERT INTO account_set_watermark(id,revision) VALUES (1,23)`)
	require.NoError(t, r.WithAccountTx(ctx, terminate))
	require.Equal(t, int64(24), pgCount(t, db, setMarkSQL))
	require.Equal(t, before.IdentityRevision+1, r.Client.Account.GetX(ctx, a.ID).IdentityRevision)
	for _, id := range ids {
		row := r.Client.Account.GetX(ctx, id)
		require.NotNil(t, row.DeletedAt)
		require.Equal(t, id == p.ID || id == a.ID, row.QuotaUnblockedAtDelete)
	}
}

// Observe the real PostgreSQL result at Scan, before the reader can discard
// anything. Keep only the presence of the two nullable material columns.
type terminationMaterial struct{ pat, siwc bool }

type terminationScanner struct {
	entsql.ColumnScanner
	present map[int64]terminationMaterial
}

func (s terminationScanner) Scan(dest ...any) error {
	if err := s.ColumnScanner.Scan(dest...); err != nil {
		return err
	}
	s.present[*dest[0].(*int64)] = terminationMaterial{
		pat: *dest[len(dest)-1].(**string) != nil, siwc: *dest[len(dest)-2].(*[]byte) != nil,
	}
	return nil
}

type terminationDriver struct {
	dialect.Driver
	reads []map[int64]terminationMaterial
}

type terminationTx struct {
	dialect.Tx
	driver *terminationDriver
}

func (d *terminationDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &terminationTx{tx, d}, nil
}

func (d *terminationDriver) Query(ctx context.Context, q string, args, v any) error {
	return d.observe(q, v, d.Driver.Query(ctx, q, args, v))
}

func (tx *terminationTx) Query(ctx context.Context, q string, args, v any) error {
	return tx.driver.observe(q, v, tx.Tx.Query(ctx, q, args, v))
}

func (d *terminationDriver) observe(q string, v any, err error) error {
	if err == nil && strings.Contains(q, "codex_pat_key") {
		rows := v.(*entsql.Rows)
		present := make(map[int64]terminationMaterial)
		d.reads = append(d.reads, present)
		rows.ColumnScanner = terminationScanner{rows.ColumnScanner, present}
	}
	return err
}

func TestReentryTerminateProjectionPG(t *testing.T) {
	ctx := t.Context()
	seed, pool := newPGReposShared(t), pgSharedPool(t)
	pat := seedPGTemplateOfType(t, seed, "pat", credential.TypeCodexPAT).ID
	siwc := seedPGTemplateOfType(t, seed, "siwc", credential.TypeSIWC).ID
	oauth := seedPGTemplateOfType(t, seed, "oauth", credential.TypeCodexOAuth).ID
	at := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	var ids []int64
	names := make(map[int64]string)
	want := make(map[int64]terminationMaterial)
	for _, tpl := range []int64{pat, siwc} {
		for _, kind := range []string{"ok", "rule", "sdk", "ineligible", "unknown", "no-source", "disabled", "cross-face",
			"no-email", "no-subject", "bad-installation", "bad-revision", "bad-epoch", "no-key", "no-refresh"} {
			if tpl == pat && kind == "no-refresh" {
				continue
			}
			label, other := "pat/"+kind, siwc
			if tpl == siwc {
				label, other = "siwc/"+kind, pat
			}
			a := seedPGAccount(t, seed, tpl, label)
			ids = append(ids, a.ID)
			names[a.ID] = label
			subject := fmt.Sprintf("subject-%d", a.ID)
			if tpl == pat {
				seedCodexKeyExtPG(t, seed, a.ID, "pat@example.invalid", subject, "fixture")
			} else {
				_, err := seed.UpsertAccountExt(ctx, &domain.AccountExt{
					AccountID: a.ID, CredentialType: credential.TypeSIWC,
					CodexIdentity: &domain.CodexIdentity{InstallationID: "installation"},
					CodexEmail:    new("test@example.invalid"), CodexAccountID: &subject,
					CodexOAuthToken: new("fixture"), CodexOAuthRefreshToken: new("fixture"),
					SIWCProfile: []byte(fmt.Sprintf(`{"email":"test@example.invalid","subject":%q}`, subject)),
				})
				require.NoError(t, err)
			}
			switch kind {
			case "ok", "rule":
				want[a.ID] = terminationMaterial{pat: tpl == pat, siwc: tpl == siwc}
				if kind == "rule" {
					require.NoError(t, seed.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, domain.FailureSourceRule, at, "fixture"))
				}
			case "sdk", "ineligible", "unknown":
				require.NoError(t, seed.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, kind, at, "fixture"))
			case "no-source":
				pgExec(t, pool, `UPDATE accounts SET failed_at=$2, failure_source=NULL WHERE id=$1`, a.ID, at)
			case "disabled":
				pgExec(t, pool, `UPDATE accounts SET enabled=false WHERE id=$1`, a.ID)
			case "cross-face":
				pgExec(t, pool, `UPDATE accounts SET template_id=$2 WHERE id=$1`, a.ID, other)
			case "no-email":
				pgExec(t, pool, `UPDATE account_exts SET codex_email=NULL WHERE account_id=$1`, a.ID)
			case "no-subject":
				pgExec(t, pool, `UPDATE account_exts SET codex_account_id='' WHERE account_id=$1`, a.ID)
			case "bad-installation":
				pgExec(t, pool, `UPDATE account_exts SET codex_identity=jsonb_set(codex_identity,'{installation_id}','123') WHERE account_id=$1`, a.ID)
			case "bad-revision":
				pgExec(t, pool, `UPDATE accounts SET identity_revision=0 WHERE id=$1`, a.ID)
			case "bad-epoch":
				pgExec(t, pool, `UPDATE accounts SET failure_epoch=0 WHERE id=$1`, a.ID)
			case "no-key":
				pgExec(t, pool, `UPDATE account_exts SET codex_pat_key=NULL, codex_oauth_token=NULL WHERE account_id=$1`, a.ID)
			case "no-refresh":
				pgExec(t, pool, `UPDATE account_exts SET codex_oauth_refresh_token='' WHERE account_id=$1`, a.ID)
			}
		}
	}
	// The OAuth template's fingerprint only needs to know the same-face PAT
	// extension is complete. A missing key must not become usable either.
	mixed := seedPGAccount(t, seed, oauth, "mixed")
	missing := seedPGAccount(t, seed, oauth, "missing")
	seedCodexKeyExtPG(t, seed, mixed.ID, "test@example.invalid", "mixed", "fixture")
	seedCodexKeyExtPG(t, seed, missing.ID, "test@example.invalid", "missing", "")
	ids = append(ids, mixed.ID, missing.ID)
	names[mixed.ID], names[missing.ID] = "same-face", "same-face-no-key"
	want[mixed.ID] = terminationMaterial{}

	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	driver := &terminationDriver{Driver: entsql.OpenDB(dialect.Postgres, db)}
	r, err := repository.NewWithoutMigrate(ctx, driver, pool)
	require.NoError(t, err)
	seen, err := r.ReadAccountTerminations(ctx, ids)
	require.NoError(t, err)
	require.Len(t, seen, len(ids))
	require.Len(t, driver.reads, 1)
	require.NoError(t, r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		return tx.TerminateAccounts(ctx, seen, nil)
	}))
	require.Len(t, driver.reads, 2)
	for _, read := range driver.reads {
		require.Len(t, read, len(ids))
	}
	for i, id := range ids {
		t.Run(names[id], func(t *testing.T) {
			_, eligible := want[id]
			require.Equal(t, id, seen[i].AccountID)
			require.Equal(t, eligible, seen[i].QuotaKey.Fingerprint != "")
			require.Equal(t, []terminationMaterial{want[id], want[id]}, []terminationMaterial{driver.reads[0][id], driver.reads[1][id]}, "pre-read and locked read")
		})
	}
}

// Both commands run on real transaction stores. The clone has exactly these
// two writers. Do not release the first until PG reports the second blocked.
func contendAccountWrites(t *testing.T, ctx context.Context, r *repository.Repository, first, second func(*repository.Repository) error, rollback bool, blocked func()) error {
	t.Helper()
	monitor := pgSharedConn(t)
	var wg sync.WaitGroup
	defer wg.Wait()
	done := make(chan error, 1)
	err := r.WithAccountTx(ctx, func(tx repository.TxStore) error {
		if err := first(tx.(*repository.Repository)); err != nil {
			return err
		}
		wg.Go(func() {
			done <- r.WithAccountTx(ctx, func(tx repository.TxStore) error { return second(tx.(*repository.Repository)) })
		})
		if err := pgtest.WaitForBlockedWriter(ctx, monitor); err != nil {
			return err
		}
		if blocked != nil {
			blocked()
		}
		if rollback {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
	if rollback {
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	} else {
		require.NoError(t, err)
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal("second command did not finish")
		return nil
	}
}

// Each old-ID write takes the same parent lock as deletion. A committed
// winner must fence the loser. Rolling back the winner must free that very
// same observed version; a membership-only replacement does not change C.
func TestReentryDeleteRacePG(t *testing.T) {
	for _, operation := range []string{"reimport", "patch", "batch owner", "credential", "recover", "fail", "groups", "delete"} {
		for _, deleteFirst := range []bool{false, true} {
			for _, rollback := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/deleteFirst=%t/rollback=%t", operation, deleteFirst, rollback), func(t *testing.T) {
					r, db := newPGReposShared(t), pgSharedPool(t)
					ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
					defer cancel()
					a, e := seedCodexAccountWithExt(t, r, "old")
					peer := seedPGAccount(t, r, a.TemplateID, "batch-peer")
					g, h := seedPGGroup(t, r, "old"), seedPGGroup(t, r, "new")
					require.NoError(t, r.SetAccountGroups(ctx, a.ID, []int64{g.ID}))
					u := seedSupplierUser(t, r, "owner@example.invalid")
					at := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
					if operation == "recover" {
						require.NoError(t, r.FailAccountCAS(ctx, a.ID, a.IdentityRevision, a.FailureEpoch, domain.FailureSourceRule, at, "history"))
					}
					old := r.Client.Account.GetX(ctx, a.ID)
					b, err := r.FindAccountExtByCodexKey(ctx, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
					require.NoError(t, err)
					e.CodexOAuthToken = new("changed")
					remove := func(tx *repository.Repository) error { return tx.DeleteAccount(ctx, a.ID) }
					edit := func(tx *repository.Repository) error {
						switch operation {
						case "reimport":
							return tx.AdminReimportAccountExtCAS(ctx, e, b.BindingVersion)
						case "patch":
							_, err := tx.UpdateAccountsBatch(ctx, []int64{a.ID}, repository.AccountPatch{Name: new("edited"), ExpectedLifecycleRevision: &old.LifecycleRevision})
							return err
						case "batch owner":
							_, err := tx.UpdateAccountsBatch(ctx, []int64{peer.ID, a.ID}, repository.AccountPatch{SupplierUserID: &u.ID})
							return err
						case "credential":
							_, err := tx.AdminUpsertAccountExtCAS(ctx, e, old.LifecycleRevision)
							return err
						case "recover":
							return tx.RecoverAccountCAS(ctx, a.ID, old.LifecycleRevision)
						case "fail":
							return tx.FailAccountCAS(ctx, a.ID, old.IdentityRevision, old.FailureEpoch, domain.FailureSourceSDK, at, "fixture")
						case "groups":
							return tx.SetAccountGroups(ctx, a.ID, []int64{h.ID})
						default:
							return tx.DeleteAccountsBatch(ctx, []int64{peer.ID, a.ID})
						}
					}
					first, second := edit, remove
					if deleteFirst {
						first, second = remove, edit
					}
					err = contendAccountWrites(t, ctx, r, first, second, rollback, func() {
						require.Nil(t, r.Client.Account.GetX(ctx, a.ID).DeletedAt)
						require.Equal(t, int64(1), pgCount(t, db, memberCountSQL, a.ID))
					})
					if rollback || (!deleteFirst && operation == "groups") {
						require.NoError(t, err)
					} else if !deleteFirst || operation == "reimport" || operation == "delete" {
						require.ErrorIs(t, err, repository.ErrConflict)
					} else if operation == "fail" {
						require.ErrorIs(t, err, repository.ErrStaleIdentityRevision)
					} else {
						require.ErrorIs(t, err, repository.ErrNotFound)
					}
					editWins := deleteFirst == rollback
					deleted := !editWins || operation == "delete" || (operation == "groups" && !deleteFirst)
					got := r.Client.Account.GetX(ctx, a.ID)
					require.Equal(t, deleted, got.DeletedAt != nil)
					var mark int64
					if deleted {
						mark = 1
					}
					require.Equal(t, mark, pgCount(t, db, setMarkSQL))
					wantC := old.LifecycleRevision + 1
					if !deleted && operation == "groups" {
						wantC--
					}
					require.Equal(t, wantC, got.LifecycleRevision)
					if editWins && operation == "groups" && !deleted {
						require.Equal(t, []int64{h.ID}, got.QueryGroups().IDsX(ctx))
					} else if deleted {
						require.Zero(t, pgCount(t, db, memberCountSQL, a.ID))
					} else {
						require.Equal(t, []int64{g.ID}, got.QueryGroups().IDsX(ctx))
					}
					wantK, wantE := old.IdentityRevision, old.FailureEpoch
					newMaterial := editWins && (operation == "reimport" || operation == "credential")
					if newMaterial {
						wantK++
					}
					if editWins && (operation == "recover" || operation == "fail") {
						wantE++
					}
					require.Equal(t, wantK, got.IdentityRevision)
					require.Equal(t, wantE, got.FailureEpoch)
					require.Equal(t, newMaterial, currentAccessToken(t, r, a.ID) == "changed")
					require.Equal(t, editWins && operation == "patch", got.Name == "edited")
					other := r.Client.Account.GetX(ctx, peer.ID)
					require.Equal(t, editWins && operation == "delete", other.DeletedAt != nil)
					require.Equal(t, editWins && operation == "batch owner", other.SupplierUserID != nil)
					require.Equal(t, got.SupplierUserID, other.SupplierUserID)
				})
			}
		}
	}
}

func TestReentryDeleteRaceLegacyProxyPG(t *testing.T) {
	for _, proxyFirst := range []bool{false, true} {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("proxyFirst=%t/rollback=%t", proxyFirst, rollback), func(t *testing.T) {
				r, db := newPGReposShared(t), pgSharedPool(t)
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				a, e := seedCodexAccountWithExt(t, r, "legacy")
				first := seedPGProxyNamed(t, r, "first")
				tail, err := r.Proxies.CreateProxy(ctx, createOf(domain.Proxy{Name: "tail", Scheme: domain.ProxySchemeHTTP, Host: "tail.example", Port: 3128, Enabled: true}))
				require.NoError(t, err)
				g, h := seedPGGroup(t, r, "old"), seedPGGroup(t, r, "new")
				_, err = r.UpdateAccountsBatch(ctx, []int64{a.ID}, repository.AccountPatch{GroupIDs: &[]int64{g.ID}, ProxyIDs: &[]int64{first, tail}})
				require.NoError(t, err)
				seedReentryTombstone(t, r, a.ID)
				before := r.Client.Account.GetX(ctx, a.ID)
				require.Equal(t, &first, before.ProxyID)
				require.Equal(t, []int64{tail}, before.AdditionalProxyIds)
				require.Equal(t, []int64{g.ID}, before.QueryGroups().IDsX(ctx))
				lookup := func() *repository.AccountBinding {
					t.Helper()
					b, err := r.FindAccountExtByCodexKey(ctx, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
					require.NoError(t, err)
					return b
				}
				b := lookup()
				e.AccountID = 0
				transfer := func(tx *repository.Repository) error {
					_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: "fresh", TemplateID: a.TemplateID, MaxConcurrency: 8,
						ProxyID: &tail, AdditionalProxyIDs: []int64{first}}, e, &h.ID, b)
					return err
				}
				remove := func(tx *repository.Repository) error { return tx.DeleteProxy(ctx, tail) }
				left, right := transfer, remove
				if proxyFirst {
					left, right = remove, transfer
				}
				err = contendAccountWrites(t, ctx, r, left, right, rollback, nil)
				if rollback {
					require.NoError(t, err)
				} else if proxyFirst {
					require.ErrorIs(t, err, repository.ErrStaleRevision)
				} else {
					require.ErrorIs(t, err, repository.ErrConflict, "new live multi-proxy account blocks deletion")
				}
				old := r.Client.Account.GetX(ctx, a.ID)
				require.Nil(t, old.ProxyID)
				require.Empty(t, old.AdditionalProxyIds)
				require.Equal(t, before.DeletedAt, old.DeletedAt)
				require.Equal(t, before.LifecycleRevision+1, old.LifecycleRevision)
				require.Equal(t, before.IdentityRevision+1, old.IdentityRevision)
				require.Equal(t, before.FailureEpoch, old.FailureEpoch)
				current := lookup()
				require.Equal(t, b.BindingID, current.BindingID)
				_, proxyErr := r.GetProxy(ctx, tail)
				if proxyFirst == rollback {
					require.NoError(t, proxyErr)
					require.NotEqual(t, a.ID, current.AccountID)
					require.Zero(t, pgCount(t, db, memberCountSQL, a.ID))
					require.Equal(t, int64(1), pgCount(t, db, setMarkSQL))
					fresh := r.Client.Account.GetX(ctx, current.AccountID)
					require.Nil(t, fresh.DeletedAt)
					require.Equal(t, &tail, fresh.ProxyID)
					require.Equal(t, []int64{first}, fresh.AdditionalProxyIds)
					require.Equal(t, []int64{h.ID}, fresh.QueryGroups().IDsX(ctx))
				} else {
					require.ErrorIs(t, proxyErr, repository.ErrNotFound)
					require.Equal(t, a.ID, current.AccountID)
					require.Equal(t, []int64{g.ID}, old.QueryGroups().IDsX(ctx))
					require.Zero(t, pgCount(t, db, setMarkSQL))
					require.Zero(t, pgCount(t, db, `SELECT count(*) FROM accounts WHERE deleted_at IS NULL`))
				}
			})
		}
	}
}

// Pause the actual first template UPDATE, without locking any business row
// from the test. Only release it once PostgreSQL sees both links of the chain.
func TestReentryDeleteRaceTemplatesPG(t *testing.T) {
	for _, op := range []string{"terminate", "transfer", "patch ascending", "patch descending"} {
		t.Run(op, func(t *testing.T) {
			r, db := newPGReposShared(t), pgSharedPool(t)
			lo := seedPGTemplateOfType(t, r, "low", credential.TypeCodexPAT).ID
			hi := seedPGTemplateOfType(t, r, "high", credential.TypeCodexPAT).ID
			require.Less(t, lo, hi)
			ids := []int64{hi, lo}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			var run func() error
			var source *repository.AccountBinding
			switch op {
			case "terminate":
				a := seedPGAccount(t, r, lo, "first")
				b := seedPGAccount(t, r, hi, "second")
				run = func() error { return r.DeleteAccountsBatch(ctx, []int64{b.ID, a.ID}) }
			case "transfer":
				a := seedPGAccount(t, r, lo, "bound")
				seedCodexKeyExtPG(t, r, a.ID, "test@example.invalid", "source", "before")
				require.NoError(t, r.DeleteAccount(ctx, a.ID))
				material := &domain.AccountExt{CredentialType: credential.TypeCodexPAT, CodexEmail: new("test@example.invalid"), CodexAccountID: new("source"), CodexPATKey: new("after")}
				var err error
				source, err = r.FindAccountExtByCodexKey(ctx, *material.CodexEmail, *material.CodexAccountID, material.CredentialType)
				require.NoError(t, err)
				run = func() error {
					return r.WithAccountTx(ctx, func(tx repository.TxStore) error {
						_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: "new", TemplateID: hi, MaxConcurrency: 8}, material, nil, source)
						return err
					})
				}
			default:
				patch := []int64{lo, hi}
				if op == "patch descending" {
					patch = []int64{hi, lo}
				}
				run = func() error {
					return r.UpdateTemplatesBatch(ctx, patch, repository.TemplatePatch{Models: &[]string{"updated"}})
				}
			}
			pgExec(t, db, `CREATE FUNCTION pause_template_delete() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN PERFORM pg_advisory_xact_lock(91301); RETURN NEW; END $$;
				CREATE TRIGGER pause_delete AFTER UPDATE OF deleted_at ON templates FOR EACH ROW EXECUTE FUNCTION pause_template_delete()`)
			gate, err := pgSharedConn(t).Begin(ctx)
			require.NoError(t, err)
			var wg sync.WaitGroup
			defer wg.Wait()
			defer gate.Rollback(ctx)
			var holder int
			require.NoError(t, gate.QueryRow(ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(91301)`).Scan(&holder))
			waitBehind := func(pid int) int {
				t.Helper()
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for {
					var waiting int
					require.NoError(t, db.QueryRow(ctx, `SELECT COALESCE(max(pid),0) FROM pg_stat_activity
						WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting))
					if waiting != 0 {
						return waiting
					}
					select {
					case <-tick.C:
					case <-ctx.Done():
						t.Fatal("no matching PostgreSQL wait edge")
					}
				}
			}
			var delErr, otherErr error
			wg.Go(func() { delErr = r.DeleteTemplatesBatch(ctx, ids) })
			deleting := waitBehind(holder)
			wg.Go(func() { otherErr = run() })
			waitBehind(deleting) // row lock or the ordered write fence are both valid
			t.Log("PostgreSQL confirmed competing command -> template deletion -> test gate")
			require.NoError(t, gate.Commit(ctx))
			wg.Wait()
			var state interface{ SQLState() string }
			if errors.As(delErr, &state) || errors.As(otherErr, &state) {
				t.Fatalf("template command pair failed with SQLSTATE %s", state.SQLState())
			}
			require.NoError(t, delErr)
			require.Equal(t, []int64{hi, lo}, ids)
			require.Equal(t, int64(2), pgCount(t, db, `SELECT count(*) FROM templates WHERE deleted_at IS NOT NULL`))
			if source != nil {
				require.ErrorIs(t, otherErr, repository.ErrStaleRevision)
				require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM account_exts WHERE id=$1 AND account_id=$2`, source.BindingID, source.AccountID))
				require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM accounts`))
				require.Equal(t, int64(1), pgCount(t, db, setMarkSQL))
				return
			}
			require.NoError(t, otherErr)
			if op == "terminate" {
				require.Equal(t, int64(2), pgCount(t, db, `SELECT count(*) FROM accounts WHERE deleted_at IS NOT NULL`))
				require.Equal(t, int64(1), pgCount(t, db, setMarkSQL))
			} else {
				require.Equal(t, int64(2), pgCount(t, db, `SELECT count(*) FROM templates WHERE models->>0='updated'`))
			}
		})
	}
}

func TestReentrySetOrderPG(t *testing.T) {
	for _, transfer := range []bool{false, true} {
		for _, rollback := range []bool{false, true} {
			t.Run(fmt.Sprintf("transfer=%t/rollback=%t", transfer, rollback), func(t *testing.T) {
				r, db := newPGReposShared(t), pgSharedPool(t)
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				left := seedPGAccount(t, r, seedPGTemplate(t, r).ID, "left")
				gid := seedPGGroup(t, r, "left").ID
				require.NoError(t, r.SetAccountGroups(ctx, left.ID, []int64{gid}))
				right, e := seedCodexAccountWithExt(t, r, "right")
				second := func(tx *repository.Repository) error { return tx.DeleteAccount(ctx, right.ID) }
				if transfer {
					require.NoError(t, r.DeleteAccount(ctx, right.ID))
					prev, err := r.FindAccountExtByCodexKey(ctx, *e.CodexEmail, *e.CodexAccountID, e.CredentialType)
					require.NoError(t, err)
					e.AccountID = 0
					second = func(tx *repository.Repository) error {
						_, err := tx.CreateBoundAccount(ctx, &domain.Account{Name: "new", TemplateID: right.TemplateID, MaxConcurrency: 8}, e, nil, prev)
						return err
					}
				}
				before := pgCount(t, db, setMarkSQL)
				first := func(tx *repository.Repository) error {
					if err := tx.DeleteAccountsBatch(ctx, []int64{left.ID}); err != nil {
						return err
					}
					seen, err := tx.Groups.CompileStalenessSnapshot(ctx)
					require.NoError(t, err)
					require.Equal(t, before+1, seen.AccountSetRevision)
					return nil
				}
				err := contendAccountWrites(t, ctx, r, first, second, rollback, func() {
					require.Equal(t, before, pgCount(t, db, setMarkSQL))
					require.Equal(t, int64(1), pgCount(t, db, memberCountSQL, left.ID))
					require.Equal(t, int64(1), pgCount(t, db, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND cardinality(pg_blocking_pids(pid))>0 AND query ILIKE '%UPDATE account_set_watermark%'`))
				})
				require.NoError(t, err)
				want := before + 2
				if rollback {
					want--
				}
				require.Equal(t, want, pgCount(t, db, setMarkSQL))
				require.Equal(t, rollback, r.Client.Account.GetX(ctx, left.ID).DeletedAt == nil)
				require.Equal(t, rollback, pgCount(t, db, memberCountSQL, left.ID) == 1)
				require.NotNil(t, r.Client.Account.GetX(ctx, right.ID).DeletedAt)
			})
		}
	}
}
