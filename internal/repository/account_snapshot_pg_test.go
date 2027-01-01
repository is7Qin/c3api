// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/schema/field"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/accountext"
	"github.com/is7qin/c3api/internal/ent/migrate"
	"github.com/is7qin/c3api/internal/repository"
)

// Observe only this reader's real transaction. Fixture writes and the reference
// ent query use a separate handle on the same private clone.
type snapshotDriver struct {
	dialect.Driver
	events    []string
	reads     map[string]*snapshotRows
	afterScan func(table string, n int, dest []any) error
	tailError string
}

type snapshotTx struct {
	dialect.Tx
	d *snapshotDriver
}

type snapshotRows struct {
	entsql.ColumnScanner
	d           *snapshotDriver
	table       string
	columns     []string
	args        []any
	next, scans int
	eof, closed bool
}

func observeSnapshot(t *testing.T) (*repository.GroupRepo, *snapshotDriver) {
	t.Helper()
	pool := pgSharedPool(t)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	d := &snapshotDriver{Driver: entsql.OpenDB(dialect.Postgres, db), reads: make(map[string]*snapshotRows)}
	r, err := repository.NewWithoutMigrate(t.Context(), d, pool)
	require.NoError(t, err)
	return r.Groups, d
}

func (d *snapshotDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	d.events = append(d.events, "begin")
	return &snapshotTx{tx, d}, nil
}

func (d *snapshotDriver) Query(context.Context, string, any, any) error {
	return errors.New("snapshot query outside transaction")
}

func (tx *snapshotTx) Exec(ctx context.Context, q string, args, v any) error {
	if q != "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY" || len(args.([]any)) != 0 {
		return errors.New("unexpected snapshot statement")
	}
	tx.d.events = append(tx.d.events, "set")
	return tx.Tx.Exec(ctx, q, args, v)
}

func (tx *snapshotTx) Query(ctx context.Context, q string, args, v any) error {
	if err := tx.Tx.Query(ctx, q, args, v); err != nil {
		return err
	}
	rows := v.(*entsql.Rows)
	cols, err := rows.Columns()
	if err != nil {
		rows.Close()
		return err
	}
	_, from, _ := strings.Cut(q, "FROM ")
	table := strings.Trim(strings.Fields(from)[0], `"`)
	if table == "account_exts" && (!strings.HasPrefix(from, "account_exts e JOIN accounts a ON a.id = e.account_id") ||
		!strings.Contains(q, "a.identity_revision, a.failure_epoch, a.bps_auth_epoch,") || !strings.Contains(q, "a.lifecycle_revision, a.proxy_id, a.additional_proxy_ids, e.xmin::text::bigint, e.id")) {
		rows.Close()
		return errors.New("ext and revisions must come from one live-parent join")
	}
	r := &snapshotRows{ColumnScanner: rows.ColumnScanner, d: tx.d, table: table, columns: cols, args: args.([]any)}
	tx.d.events = append(tx.d.events, table)
	tx.d.reads[table] = r
	rows.ColumnScanner = r
	return nil
}

func (tx *snapshotTx) Commit() error {
	tx.d.events = append(tx.d.events, "commit")
	return tx.Tx.Commit()
}

func (tx *snapshotTx) Rollback() error {
	err := tx.Tx.Rollback()
	if err == nil {
		tx.d.events = append(tx.d.events, "rollback")
	}
	return err
}

func (r *snapshotRows) Next() bool {
	if r.ColumnScanner.Next() {
		r.next++
		return true
	}
	r.eof = true
	return false
}

func (r *snapshotRows) Scan(dest ...any) error {
	if err := r.ColumnScanner.Scan(dest...); err != nil {
		return err
	}
	r.scans++
	if r.d.afterScan != nil {
		return r.d.afterScan(r.table, r.scans, dest)
	}
	return nil
}

var errSnapshotRead = errors.New("injected snapshot read error")

func (r *snapshotRows) Err() error {
	if err := r.ColumnScanner.Err(); err != nil {
		return err
	}
	if r.eof && r.table == r.d.tailError {
		return errSnapshotRead
	}
	return nil
}

func (r *snapshotRows) Close() error {
	if !r.closed {
		r.d.events = append(r.d.events, "close "+r.table)
		r.closed = true
	}
	return r.ColumnScanner.Close()
}

// The generated reader uses NullInt64, the direct reader scans non-null IDs
// into the entity. Fault injection always happens after a successful PG Scan.
func snapshotID(dest any) *int64 {
	if v, ok := dest.(*sql.NullInt64); ok {
		return &v.Int64
	}
	return dest.(*int64)
}

// Every result must close before the next statement. Both template queries are
// bounded by distinct templates, never by the number of matching accounts.
func (d *snapshotDriver) checkReads(t *testing.T, groupID int64, templateIDs ...any) {
	t.Helper()
	tables := []string{"accounts", "templates", "template_exts", "account_exts", "proxies"}
	if groupID == 0 {
		tables = append(tables, "groups", "account_groups")
	}
	want := []string{"begin", "set"}
	for _, table := range tables {
		want = append(want, table, "close "+table)
	}
	require.Equal(t, append(want, "commit"), d.events)
	for _, table := range tables {
		r := d.reads[table]
		require.True(t, r.closed && r.eof && r.scans == r.next, table)
		switch table {
		case "templates", "template_exts":
			require.Len(t, r.args, len(templateIDs))
			for _, id := range templateIDs {
				require.True(t, slices.Contains(r.args, id), table)
			}
		case "accounts", "account_exts":
			if groupID != 0 {
				require.True(t, len(r.args) == 1 && r.args[0] == groupID, table)
			} else {
				require.Zero(t, len(r.args), table)
			}
		default:
			require.Zero(t, len(r.args), table)
		}
	}
	require.Equal(t, account.Columns, d.reads["accounts"].columns)
	require.Equal(t, []string{"account_id", "credential_type", "codex_identity", "codex_oauth_token",
		"codex_oauth_refresh_token", "codex_oauth_expires_at", "codex_pat_key", "codex_email", "codex_account_id",
		"identity_revision", "failure_epoch", "bps_auth_epoch", "lifecycle_revision", "proxy_id", "additional_proxy_ids", "xmin", "id"}, d.reads["account_exts"].columns)
	if groupID == 0 {
		require.Equal(t, []string{"account_id", "group_id"}, d.reads["account_groups"].columns)
	}
}

// A read-only snapshot normally sees equal revisions. Change only the targets
// from the real ext Scan to prove that K/E travel with the material and a
// disagreement about the configuration revision rejects the entire load.
func TestLoadGroupsAccountsPairsCredentialWithItsOwnRevision(t *testing.T) {
	ctx := t.Context()
	seed := newPGReposShared(t)
	tpl := seedPGTemplateOfType(t, seed, "paired", credential.TypeCodexOAuth)
	gid := seedPGGroup(t, seed, "paired").ID
	id := u39CreateAccount(t, seed, tpl.ID, "paired")
	require.NoError(t, seed.Accounts.SetAccountGroups(ctx, id, []int64{gid}))
	require.True(t, seed.Client.AccountExt.Create().SetAccountID(id).SetCredentialType(string(credential.TypeCodexOAuth)).
		SetCodexIdentity(&domain.IdentityEnvelope{"installation_id": json.RawMessage(`"inst-1"`)}).
		SetCodexOauthToken("at-1").SetCodexOauthRefreshToken("rt-1").SetCodexAccountID("codex-up-1").Exec(ctx) == nil)
	r, d := observeSnapshot(t)
	d.afterScan = func(table string, _ int, dest []any) error {
		switch table {
		case "accounts":
			require.True(t, *snapshotID(dest[13]) == 1 && *snapshotID(dest[10]) == 1 && *snapshotID(dest[12]) == 1)
		case "account_exts":
			k, e := dest[9].(*int64), dest[10].(*int64)
			require.True(t, *k == 1 && *e == 1 && *dest[12].(*int64) == 1)
			*k, *e = 9, 11
		}
		return nil
	}
	groups, err := r.LoadGroupsAccounts(ctx)
	require.NoError(t, err)
	d.checkReads(t, 0, tpl.ID)
	require.Equal(t, 1, d.reads["accounts"].scans)
	require.Equal(t, 1, d.reads["account_exts"].scans)
	require.True(t, len(groups) == 1 && len(groups[gid]) == 1)
	a := groups[gid][0]
	require.True(t, a.ID == id && a.Ext != nil && a.Ext.AccountID == id && a.Ext.CodexOAuthRefreshToken != nil && *a.Ext.CodexOAuthRefreshToken == "rt-1")
	require.Equal(t, int64(9), a.IdentityRevision)
	require.Equal(t, int64(11), a.FailureEpoch)
	d.events = nil
	d.afterScan = func(table string, _ int, dest []any) error {
		if table == "account_exts" {
			*dest[12].(*int64) = 2
		}
		return nil
	}
	groups, err = r.LoadGroupsAccounts(ctx)
	require.True(t, groups == nil && errors.Is(err, repository.ErrStaleRevision))
	require.Equal(t, "rollback", d.events[len(d.events)-1])
}

func checkSnapshotParentColumns(t *testing.T) {
	t.Helper()
	type column struct {
		name     string
		typ      field.Type
		nullable bool
	}
	want := []column{
		{"id", field.TypeInt64, false}, {"name", field.TypeString, false}, {"template_id", field.TypeInt64, false},
		{"base_url", field.TypeString, true}, {"upstream_key", field.TypeString, false}, {"max_concurrency", field.TypeInt, false},
		{"last_error", field.TypeString, true}, {"last_used_at", field.TypeTime, true}, {"failed_at", field.TypeTime, true},
		{"failure_source", field.TypeString, true}, {"failure_epoch", field.TypeInt64, false}, {"enabled", field.TypeBool, false},
		{"lifecycle_revision", field.TypeInt64, false}, {"identity_revision", field.TypeInt64, false}, {"upstream_cost_multiplier_bp", field.TypeInt, false},
		{"cache_domain", field.TypeString, true}, {"supplier_user_id", field.TypeInt64, true}, {"proxy_id", field.TypeInt64, true},
		{"updated_at", field.TypeTime, false}, {"deleted_at", field.TypeTime, true}, {"created_at", field.TypeTime, false},
		{"additional_proxy_ids", field.TypeJSON, false}, {"bps_auth_epoch", field.TypeInt64, true}, {"quota_unblocked_at_delete", field.TypeBool, false},
	}
	require.Len(t, account.Columns, len(want))
	// The migration puts the foreign key last, unlike the SELECT projection.
	byName := make(map[string]column)
	for _, c := range migrate.AccountsColumns {
		byName[c.Name] = column{c.Name, c.Type, c.Nullable}
	}
	require.Len(t, byName, len(want))
	for i, c := range want {
		require.Equal(t, c.name, account.Columns[i])
		require.Equal(t, c, byName[c.name])
	}
}

type scanFixture struct {
	group, second, empty, deleted int64
	static, oauth                 int64
	ids                           []int64
	proxies                       map[int64]*domain.Proxy
}

// Four parents without ext (so ext cannot mask stale parent fields), four
// with ext, then one tombstone with a retained physical edge and extension.
func seedScanFixture(t *testing.T, seed *repository.Repository) scanFixture {
	t.Helper()
	ctx := t.Context()
	at := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	f := scanFixture{
		group: seedPGGroup(t, seed, "first").ID, second: seedPGGroup(t, seed, "second").ID,
		empty: seedPGGroup(t, seed, "empty").ID, deleted: seedPGGroup(t, seed, "deleted").ID,
		static:  seedPGTemplateOfType(t, seed, "static", credential.TypeAPIKey).ID,
		oauth:   seedPGTemplateOfType(t, seed, "oauth", credential.TypeCodexOAuth).ID,
		proxies: make(map[int64]*domain.Proxy),
	}
	seedTemplateExt(t, seed, &domain.TemplateExt{TemplateID: f.oauth, CredentialType: credential.TypeCodexOAuth, StripImageTools: new(true)})
	owner := seedSupplierUser(t, seed, "owner@example.invalid").ID
	first, second := seedPGProxyNamed(t, seed, "first"), seedPGProxyNamed(t, seed, "second")
	for _, id := range []int64{first, second} {
		p, err := seed.GetProxy(ctx, id)
		require.NoError(t, err)
		f.proxies[id] = &p
	}
	for i, name := range []string{"long", "nulls", "short", "empty", "one", "pat", "two", "ungrouped", "dead"} {
		tpl := f.static
		if i >= 4 {
			tpl = f.oauth
		}
		ts := at.Add(time.Duration(i) * time.Hour)
		a := seed.Client.Account.Create().SetName(name).SetTemplateID(tpl).SetUpstreamKey("key-" + name).
			SetMaxConcurrency(i + 2).SetUpstreamCostMultiplierBp(i * 300).SetCreatedAt(ts).SetUpdatedAt(ts.Add(time.Minute)).
			SetLifecycleRevision(int64(i + 40)).SetIdentityRevision(int64(i + 20)).SetFailureEpoch(int64(i + 10))
		if name != "ungrouped" {
			a.AddGroupIDs(f.group)
		}
		if name == "one" {
			a.AddGroupIDs(f.second, f.deleted)
		}
		if name == "dead" {
			a.SetDeletedAt(at).SetQuotaUnblockedAtDelete(true)
		}
		if i%2 == 0 {
			a.SetBaseURL("https://" + name + ".invalid").SetLastError("error-" + name).SetFailureSource("source-" + name).
				SetLastUsedAt(ts.Add(2 * time.Minute)).SetFailedAt(ts.Add(3 * time.Minute)).SetCacheDomain("cache-" + name).
				SetSupplierUserID(owner).SetBpsAuthEpoch(int64(i + 1))
			if i%4 == 0 {
				a.SetEnabled(false).SetProxyID(first).SetAdditionalProxyIds([]int64{second, 91000 + int64(i)})
			} else {
				a.SetProxyID(second).SetAdditionalProxyIds([]int64{first})
			}
		}
		if name == "empty" {
			a.SetLastError("").SetCacheDomain("")
		}
		row, err := a.Save(ctx)
		require.NoError(t, err)
		if name != "dead" {
			f.ids = append(f.ids, row.ID)
		}
		if tpl == f.static {
			continue
		}
		ext := seed.Client.AccountExt.Create().SetAccountID(row.ID)
		if name == "pat" {
			ext.SetCredentialType(string(credential.TypeCodexPAT)).SetCodexPatKey("fixture")
		} else {
			ext.SetCredentialType(string(credential.TypeCodexOAuth)).SetCodexOauthToken("access-" + name).
				SetCodexOauthRefreshToken("refresh-" + name).SetCodexOauthExpiresAt(ts.Add(4 * time.Minute)).
				SetCodexEmail(name + "@example.invalid").SetCodexAccountID("subject-" + name).
				SetCodexIdentity(&domain.IdentityEnvelope{"installation_id": json.RawMessage(fmt.Sprintf("%q", name)),
					"siwc": json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))})
		}
		require.True(t, ext.Exec(ctx) == nil, "create synthetic extension")
	}
	require.NoError(t, seed.Client.Group.UpdateOneID(f.deleted).SetDeletedAt(at).Exec(ctx))
	require.NoError(t, seed.Client.Template.UpdateOneID(f.static).SetDeletedAt(at).Exec(ctx))
	return f
}

func TestReentryScanWorkPG(t *testing.T) {
	checkSnapshotParentColumns(t)
	ctx := t.Context()
	f := seedScanFixture(t, newPGReposShared(t))
	timeColumns := [...]int{7, 8, 18, 19, 20} // last_used_at, failed_at, updated_at, deleted_at, created_at
	type work struct {
		mode, table            string
		rows, vectors, targets int
		base                   *any
		first                  []any
		timeReads, timeMisses  [len(timeColumns)]int
		timeAliases            int
	}
	var results []*work
	for _, mode := range []string{"full", "group"} {
		r, d := observeSnapshot(t)
		tables := []string{"accounts", "account_exts"}
		want := []int{7, 3}
		gid := f.group
		if mode == "full" {
			tables = append(tables, "account_groups")
			want = []int{8, 4, 9} // includes the physical edge to the deleted group
			gid = 0
		}
		byTable := make(map[string]*work)
		for _, table := range tables {
			w := &work{mode: mode, table: table}
			byTable[table] = w
			results = append(results, w)
		}
		d.afterScan = func(table string, n int, dest []any) error {
			w := byTable[table]
			if w == nil {
				return nil
			}
			w.rows++
			if table == "accounts" {
				// The driver checks the outer destination even for a NULL time.
				var times [len(timeColumns)]any
				for i, col := range timeColumns {
					w.timeReads[i]++
					if _, ok := dest[col].(sql.Scanner); !ok {
						w.timeMisses[i]++
					}
					if slices.Contains(times[:i], dest[col]) {
						w.timeAliases++
					}
					times[i] = dest[col]
				}
			}
			if n == 1 {
				// Keep both allocations live. Retaining only dest would miss
				// a reused vector whose column pointers are replaced in place.
				w.base, w.first = &dest[0], slices.Clone(dest)
				return nil
			}
			if w.base != &dest[0] {
				w.vectors++
			}
			for i, p := range dest {
				if w.first[i] != p {
					w.targets++
				}
			}
			return nil
		}
		var rows []*domain.Account
		var err error
		if mode == "full" {
			_, rows, err = r.LoadGroupsAccountsFull(ctx)
		} else {
			rows, err = r.LoadGroupAccounts(ctx, gid)
		}
		require.NoError(t, err)
		d.checkReads(t, gid, f.static, f.oauth)
		require.True(t, mode == "full" || d.reads["account_groups"] == nil)
		for _, id := range f.ids[:want[0]] {
			a := fenceAccountOf(rows, id)
			require.True(t, a != nil && (a.Ext != nil) == (a.TemplateID == f.oauth))
		}
		for i, table := range tables {
			w := byTable[table]
			require.Equal(t, want[i], d.reads[table].next)
			require.Equal(t, want[i], w.rows)
			require.Equal(t, len(d.reads[table].columns), len(w.first))
			w.base, w.first = nil, nil
		}
	}
	for _, w := range results {
		t.Run(w.mode+"-"+w.table, func(t *testing.T) {
			t.Logf("rows=%d vectors=%d targets=%d", w.rows, w.vectors, w.targets)
			require.Zero(t, [2]int{w.vectors, w.targets}, "replaced Scan vectors and column pointers after row one")
		})
		if w.table == "accounts" {
			t.Run(w.mode+"-time", func(t *testing.T) {
				t.Logf("columns=%v reads=%v Scanner misses=%v aliases=%d", timeColumns, w.timeReads, w.timeMisses, w.timeAliases)
				for _, n := range w.timeReads {
					require.Equal(t, w.rows, n)
				}
				require.Zero(t, w.timeAliases)
				require.Zero(t, w.timeMisses, "time destinations must implement sql.Scanner directly")
			})
		}
	}
}

func TestReentryScanOwnershipPG(t *testing.T) {
	checkSnapshotParentColumns(t)
	ctx := t.Context()
	seed := newPGReposShared(t)
	r, d := observeSnapshot(t)
	_, empty, err := r.LoadGroupsAccountsFull(ctx)
	require.NoError(t, err)
	require.True(t, empty != nil && len(empty) == 0)
	require.Nil(t, d.reads["templates"])
	require.Nil(t, d.reads["template_exts"])
	f := seedScanFixture(t, seed)
	conn := pgSharedConn(t)
	parents, err := seed.Client.Account.Query().Where(account.DeletedAtIsNil()).All(ctx)
	require.NoError(t, err)
	want := make(map[int64]*domain.Account)
	for _, a := range parents {
		tpl, err := seed.GetTemplate(ctx, a.TemplateID)
		require.NoError(t, err)
		w := &domain.Account{
			ID: a.ID, Name: a.Name, TemplateID: a.TemplateID, Template: tpl, BaseURL: a.BaseURL, UpstreamKey: a.UpstreamKey,
			MaxConcurrency: a.MaxConcurrency, LastError: a.LastError, LastUsedAt: a.LastUsedAt, FailedAt: a.FailedAt,
			FailureSource: a.FailureSource, FailureEpoch: a.FailureEpoch, Enabled: a.Enabled, LifecycleRevision: a.LifecycleRevision,
			IdentityRevision: a.IdentityRevision, UpstreamCostMultiplierBp: &a.UpstreamCostMultiplierBp, CacheDomain: a.CacheDomain,
			ProxyID: a.ProxyID, AdditionalProxyIDs: a.AdditionalProxyIds, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, DeletedAt: a.DeletedAt,
		}
		if a.SupplierUserID != nil {
			w.SupplierUserID = *a.SupplierUserID
		}
		if a.BpsAuthEpoch != nil {
			w.BPSAuthEpoch = *a.BpsAuthEpoch
		}
		if a.ProxyID != nil {
			w.Proxy = f.proxies[*a.ProxyID]
		}
		for _, pid := range a.AdditionalProxyIds {
			w.AdditionalProxies = append(w.AdditionalProxies, f.proxies[pid])
		}
		if a.TemplateID == f.oauth {
			tpl.StripImageTools = true
			w.Ext, err = seed.GetAccountExt(ctx, a.ID)
			require.True(t, err == nil && w.Ext != nil)
			require.NoError(t, conn.QueryRow(ctx, `SELECT id, xmin::text::bigint FROM account_exts WHERE account_id=$1`, a.ID).Scan(&w.Ext.BindingID, &w.Ext.SnapshotRowXID))
		}
		want[a.ID] = w
	}
	check := func(got []*domain.Account, ids []int64) {
		t.Helper()
		require.True(t, len(got) == len(ids))
		for i, id := range ids {
			a := fenceAccountOf(got, id)
			require.True(t, a != nil && reflect.DeepEqual(want[id], a), "projection differs at fixture %d", i)
		}
	}
	groups, all, err := r.LoadGroupsAccountsFull(ctx)
	require.NoError(t, err)
	check(all, f.ids)
	check(groups[f.group], f.ids[:7])
	check(groups[f.second], f.ids[4:5])
	require.True(t, len(groups) == 3 && groups[f.empty] == nil)
	_, ok := groups[f.deleted]
	require.False(t, ok)
	for _, members := range groups {
		for _, member := range members {
			require.True(t, member == fenceAccountOf(all, member.ID))
		}
	}
	for _, gid := range []int64{f.empty, -1} {
		rows, err := r.LoadGroupAccounts(ctx, gid)
		require.NoError(t, err)
		require.True(t, rows != nil && len(rows) == 0)
	}
	scope := repository.NewTemplateLoadScope()
	single, err := r.LoadGroupAccountsScoped(ctx, f.group, scope)
	require.NoError(t, err)
	check(single, f.ids[:7])
	require.Equal(t, 2, scope.Misses())
	require.Equal(t, 5, scope.Hits())
	for _, i := range []int{0, 4} {
		a, other := fenceAccountOf(single, f.ids[i]), fenceAccountOf(single, f.ids[i+2])
		require.True(t, a.Template == other.Template)
		*a.BaseURL, *a.LastError, *a.FailureSource, *a.CacheDomain = "", "", "", ""
		*a.LastUsedAt, *a.FailedAt = time.Time{}, time.Time{}
		*a.ProxyID, a.AdditionalProxyIDs[0], *a.UpstreamCostMultiplierBp = -1, -1, -1
		if e := a.Ext; e != nil {
			*e.CodexOAuthToken, *e.CodexOAuthRefreshToken, *e.CodexEmail, *e.CodexAccountID = "", "", "", ""
			*e.CodexOAuthExpiresAt, e.CodexIdentity.InstallationID, e.SIWCProfile[0] = time.Time{}, "", 0
		}
		require.True(t, reflect.DeepEqual(want[other.ID], other))
	}
	check(all, f.ids)
	again, err := r.LoadGroupAccountsScoped(ctx, f.group, scope)
	require.NoError(t, err)
	check(again, f.ids[:7])
	require.Equal(t, 2, scope.Misses())
	require.Equal(t, 12, scope.Hits())

	// The DB's array check excludes JSON null. Supply it after real scans of
	// both sources, and a dangling FK on one parent without an extension.
	d.afterScan = func(table string, _ int, dest []any) error {
		switch table {
		case "accounts":
			switch *snapshotID(dest[0]) {
			case f.ids[3]:
				*dest[21].(*[]byte) = []byte("null")
			case f.ids[1]:
				*snapshotID(dest[2]) = -1
			}
		case "account_exts":
			if *snapshotID(dest[0]) == f.ids[5] {
				*dest[14].(*[]byte) = []byte("null")
			}
		}
		return nil
	}
	_, mixed, err := r.LoadGroupsAccountsFull(ctx)
	require.NoError(t, err)
	check(all, f.ids)
	check(again, f.ids[:7])
	want[f.ids[3]].AdditionalProxyIDs, want[f.ids[5]].AdditionalProxyIDs = nil, nil
	want[f.ids[1]].TemplateID, want[f.ids[1]].Template = -1, nil
	check(mixed, f.ids)
}

func TestReentryScanFailurePG(t *testing.T) {
	ctx := t.Context()
	seed := newPGReposShared(t)
	f := seedScanFixture(t, seed)
	r, d := observeSnapshot(t)
	// Publish a real mismatch, then repair it. A failed load must not publish
	// even the now-correct empty list (including failure in the last query).
	setType := func(ct credential.Type) {
		require.NoError(t, seed.Client.AccountExt.Update().Where(accountext.AccountIDEQ(f.ids[5])).SetCredentialType(string(ct)).Exec(ctx))
	}
	setType(credential.TypeBPS)
	_, _, err := r.LoadGroupsAccountsFull(ctx)
	require.NoError(t, err)
	before := r.LastAccountExtMismatches()
	require.True(t, len(before) == 1 && before[0].AccountID == f.ids[5])
	setType(credential.TypeCodexPAT)
	for _, tc := range []struct{ table, kind, message string }{
		{"accounts", "scan", ""}, {"accounts", "tail", ""},
		{"accounts", "null-updated_at", "missing required account timestamp"},
		{"accounts", "null-created_at", "missing required account timestamp"},
		{"account_exts", "scan", ""}, {"account_exts", "tail", ""},
		{"account_groups", "scan", ""}, {"account_groups", "tail", ""},
		{"accounts", "bad-array", "unmarshal field additional_proxy_ids"},
		{"account_exts", "bad-array", "read account proxy bindings"},
		{"account_exts", "codex", "codex_identity decode"},
		{"account_exts", "bps", "invalid identity envelope"},
		{"account_exts", "epoch", "invalid BPS auth epoch"},
		{"account_exts", "binding", "invalid account binding ID"},
		{"templates", "unexpected", `unexpected foreign-key "template_id"`},
	} {
		t.Run(tc.table+"/"+tc.kind, func(t *testing.T) {
			d.events, d.tailError = nil, ""
			if tc.kind == "tail" {
				d.tailError = tc.table
			}
			column, nullTime := strings.CutPrefix(tc.kind, "null-")
			injected := false
			d.afterScan = func(table string, n int, dest []any) error {
				if table != tc.table || n != 2 {
					return nil
				}
				if nullTime {
					if i := slices.Index(d.reads[table].columns, column); i >= 0 {
						s, ok := dest[i].(sql.Scanner)
						injected = ok && s.Scan(nil) == nil
					}
					// Stop before a missed injection can commit and replace the shared mismatch list.
					require.True(t, injected, "NULL %s not injected after second successful scan", column)
					return nil // Only the loader may reject the missing timestamp.
				}
				switch tc.kind {
				case "scan":
					return errSnapshotRead
				case "bad-array":
					col := 21
					if table == "account_exts" {
						col = 14
					}
					*dest[col].(*[]byte) = []byte(`{}`)
				case "codex", "bps":
					if tc.kind == "bps" {
						*dest[1].(*string) = string(credential.TypeBPS)
					}
					*dest[2].(*[]byte) = []byte(`[]`)
				case "epoch":
					*dest[11].(*sql.NullInt64) = sql.NullInt64{Valid: true}
				case "binding":
					*dest[16].(*int64) = 0
				case "unexpected":
					*snapshotID(dest[0]) = -1
				}
				return nil
			}
			groups, all, err := r.LoadGroupsAccountsFull(ctx)
			if nullTime {
				require.True(t, injected, "second row injection was not reached")
			}
			require.True(t, groups == nil && all == nil && err != nil)
			if nullTime {
				require.True(t, err.Error() == "load groups-accounts: accounts scan: "+tc.message, "expected fixed error without row details")
			} else if tc.message == "" {
				require.True(t, errors.Is(err, errSnapshotRead))
			} else {
				require.True(t, strings.Contains(err.Error(), tc.message))
			}
			if tc.kind == "bad-array" {
				var bad *json.UnmarshalTypeError
				require.ErrorAs(t, err, &bad)
			}
			rows := d.reads[tc.table]
			require.True(t, rows.closed && rows.scans >= 2 && rows.next == rows.scans)
			if tc.kind == "scan" || nullTime {
				require.Equal(t, 2, rows.scans)
				require.False(t, rows.eof)
			}
			if tc.kind == "tail" {
				require.True(t, rows.eof)
			}
			require.Contains(t, d.events, "close "+tc.table)
			require.NotContains(t, d.events, "commit")
			require.Equal(t, "rollback", d.events[len(d.events)-1])
			require.True(t, reflect.DeepEqual(before, r.LastAccountExtMismatches()))
		})
	}
}
