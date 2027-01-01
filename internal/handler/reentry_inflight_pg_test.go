// SPDX-License-Identifier: AGPL-3.0-or-later

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
)

// Count the actual extension queries and their page bounds, not service calls.
type inflightPageQueries struct {
	dialect.Driver
	ids       [][]int64
	fail      bool
	afterRead func()
}

func (d *inflightPageQueries) Query(ctx context.Context, query string, args, dst any) error {
	if strings.Contains(query, "account_exts") {
		if _, bounded := ctx.Deadline(); !bounded {
			return errors.New("unbounded observation read")
		}
		d.ids = append(d.ids, args.([]any)[0].([]int64))
		if d.fail {
			return errors.New("private observation failure")
		}
		if d.afterRead != nil {
			defer d.afterRead()
		}
	}
	return d.Driver.Query(ctx, query, args, dst)
}

func TestReentryInflightPagePG(t *testing.T) {
	ctx := t.Context()
	r, pool := probePGBase(t)
	owner := probePGUser(t, r, "owner@example.invalid")
	other := probePGUser(t, r, "other@example.invalid")
	static := probePGTemplate(t, r)
	tpl, err := r.CreateTemplate(ctx, &domain.Template{Name: "provider", CredentialType: credential.TypeCodexOAuth,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	bind := func(a *domain.Account) int64 {
		_, err := r.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{AccountID: a.ID, CredentialType: credential.TypeCodexPAT,
			CodexIdentity: &domain.CodexIdentity{InstallationID: "11111111-2222-3333-4444-555555555555"}, CodexPATKey: new("fixture-private")})
		require.NoError(t, err)
		var b int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM account_exts WHERE account_id=$1`, a.ID).Scan(&b))
		return b
	}
	legacyRow := probePGAccount(t, r, tpl.ID, owner.ID, "legacy")
	mineRow := probePGAccount(t, r, tpl.ID, owner.ID, "mine")
	mine, mineB := mineRow.ID, bind(mineRow)
	legacy, legacyB := legacyRow.ID, bind(legacyRow)
	require.Equal(t, legacy, mineB, "same number, different resources")
	foreignRow := probePGAccount(t, r, tpl.ID, other.ID, "foreign-only")
	foreign, foreignB := foreignRow.ID, int64(math.MaxInt64)
	bind(foreignRow)
	blank := probePGAccount(t, r, tpl.ID, owner.ID, "unconfigured").ID
	exec := func(q string, args ...any) {
		t.Helper()
		tag, err := pool.Exec(ctx, q, args...)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
	}
	exec(`UPDATE accounts SET template_id=$2 WHERE id=$1`, legacy, static.ID)
	exec(`UPDATE account_exts SET id=$2 WHERE account_id=$1`, foreign, foreignB)

	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	d := &inflightPageQueries{Driver: entsql.OpenDB(dialect.Postgres, db)}
	repos, err := repository.NewWithoutMigrate(ctx, d, pool)
	require.NoError(t, err)
	now := time.Date(2026, 8, 9, 13, 0, 0, 0, time.UTC)
	until := now.Add(2 * time.Second)
	all := domain.NewInflightSnapshot(1, until, domain.InflightComplete, map[int64]int64{owner.ID: 9},
		map[int64]int64{legacy: 4, blank: 6}, map[int64]int64{mineB: 3, legacyB: 17, foreignB: 11})
	snap := all
	reads := 0
	var between func()
	sched := stubSched{rt: []scheduler.AccountRuntime{{AccountID: mine, Concurrency: 8, ErrCount: 2, MaxConcurrency: 8}}}
	api, admin := overviewPGRouter(t, repos, sched, OpsOptions{Inflight: func(context.Context) domain.InflightSnapshot {
		reads++
		if between != nil {
			between()
			between = nil
		}
		return snap
	}})
	api.now = func() time.Time { return now }
	iss := auth.NewIssuer("scope-fixture")
	supplier := NewSupplierSurface(api, iss, pgUserStatus{repos})
	token, err := iss.Issue(owner.ID, owner.Email, string(owner.Role), 0)
	require.NoError(t, err)
	const path = "/accounts?sort=id&order=asc"
	checkPage := func(t *testing.T, query string, status domain.InflightStatus, ids ...int64) []AccountView {
		t.Helper()
		d.ids = nil
		before := reads
		req := httptest.NewRequest(http.MethodGet, SupplierSurfaceBaseURL+path+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		supplier.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, before+1, reads)
		if len(ids) == 0 {
			require.Empty(t, d.ids)
		} else {
			require.Equal(t, [][]int64{ids}, d.ids)
		}
		for _, forbidden := range []string{"binding", "foreign-only", "fixture-private", "private observation", "inflight_total", "node_id", "members"} {
			require.False(t, strings.Contains(w.Body.String(), forbidden))
		}
		var out AccountListResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Equal(t, string(status), string(out.InflightStatus))
		require.EqualValues(t, 3, out.Total)
		if status == domain.InflightUnavailable {
			require.False(t, strings.Contains(w.Body.String(), `"concurrency"`))
		}
		return out.Rows
	}
	page := func(query string, status domain.InflightStatus, ids ...int64) []AccountView {
		t.Helper()
		return checkPage(t, query, status, ids...)
	}
	require.Equal(t, http.StatusBadRequest, admin("GET", "/api/admin/accounts?group_id=-1").Code)
	require.Zero(t, reads)
	rows := page("", domain.InflightComplete, legacy, mine, blank)
	require.Len(t, rows, 3)
	require.Equal(t, new(int64(4)), rows[0].Concurrency, "static ignores legacy extension")
	require.Equal(t, new(int64(3)), rows[1].Concurrency)
	require.Equal(t, new(2), rows[1].ErrCount)
	require.Equal(t, new(int64(6)), rows[2].Concurrency, "no extension uses ordinary resource")
	require.Equal(t, new(int64(4)), page("&limit=1", domain.InflightComplete)[0].Concurrency)
	require.Equal(t, new(int64(3)), page("&offset=1&limit=1", domain.InflightComplete, mine)[0].Concurrency)
	require.Empty(t, page("&offset=3", domain.InflightComplete))
	var allRows AccountListResponse
	w := admin("GET", "/api/admin"+path)
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &allRows))
	require.Equal(t, [][]int64{{legacy, mine, foreign, blank}}, d.ids)
	require.Equal(t, new(int64(11)), allRows.Rows[2].Concurrency)

	snap = domain.NewInflightSnapshot(2, until, domain.InflightPartial, nil, nil, map[int64]int64{mineB: 5})
	rows = page("", domain.InflightPartial, legacy, mine, blank)
	require.Nil(t, rows[0].Concurrency)
	require.Equal(t, new(int64(5)), rows[1].Concurrency)
	require.Nil(t, rows[2].Concurrency)
	snap = domain.NewInflightSnapshot(3, until, domain.InflightPartial, nil, nil, map[int64]int64{foreignB: 5})
	require.Nil(t, page("", domain.InflightPartial, legacy, mine, blank)[1].Concurrency)
	snap = domain.NewInflightSnapshot(4, until, domain.InflightComplete, nil, nil, nil)
	require.Equal(t, new(int64(0)), page("", domain.InflightComplete)[1].Concurrency)
	snap = domain.InflightSnapshot{}
	require.Len(t, page("", domain.InflightUnavailable), 3)

	// The second read must re-prove every row. A failure discards only
	// this page's projection, including the earlier ordinary row.
	snap = all
	d.fail = true
	require.Len(t, page("", domain.InflightUnavailable, legacy, mine, blank), 3)
	d.fail = false
	between = func() { exec(`UPDATE accounts SET supplier_user_id=$2 WHERE id=$1`, mine, other.ID) }
	require.Len(t, page("", domain.InflightUnavailable, legacy, mine, blank), 3)
	exec(`UPDATE accounts SET supplier_user_id=$2 WHERE id=$1`, mine, owner.ID)
	between = func() { exec(`UPDATE accounts SET deleted_at=$2 WHERE id=$1`, mine, now) }
	require.Len(t, page("", domain.InflightUnavailable, legacy, mine, blank), 3)
	exec(`UPDATE accounts SET deleted_at=NULL WHERE id=$1`, mine)
	between = func() { exec(`UPDATE templates SET deleted_at=$2 WHERE id=$1`, tpl.ID, now) }
	require.Len(t, page("", domain.InflightUnavailable, legacy, mine, blank), 3)
	exec(`UPDATE templates SET deleted_at=NULL WHERE id=$1`, tpl.ID)
	between = func() {
		exec(`UPDATE templates SET credential_type=$2 WHERE id=$1`, tpl.ID, string(credential.TypeCodexPAT))
	}
	require.Len(t, page("", domain.InflightUnavailable, legacy, mine, blank), 3)
	exec(`UPDATE templates SET credential_type=$2 WHERE id=$1`, tpl.ID, string(credential.TypeCodexOAuth))
	exec(`UPDATE account_exts SET credential_type=$2 WHERE account_id=$1`, mine, string(credential.TypeSIWC))
	require.Len(t, page("", domain.InflightUnavailable, legacy, mine, blank), 3)
	exec(`UPDATE account_exts SET credential_type=$2 WHERE account_id=$1`, mine, string(credential.TypeCodexPAT))
	require.Equal(t, new(int64(3)), page("", domain.InflightComplete, legacy, mine, blank)[1].Concurrency)

	d.ids = nil
	var overview OverviewResponse
	require.NoError(t, json.Unmarshal(admin("GET", "/api/admin/overview").Body.Bytes(), &overview))
	require.EqualValues(t, 41, overview.Accounts.Concurrency)
	require.EqualValues(t, 8, overview.Accounts.MaxConcurrency)
	var top UsersTopResponse
	require.NoError(t, json.Unmarshal(admin("GET", "/api/admin/users-top").Body.Bytes(), &top))
	require.Len(t, top.Users, 1)
	require.EqualValues(t, 9, top.Users[0].Concurrency)
	require.Empty(t, d.ids)

	_, err = repos.ListAccountResources(ctx, make([]int64, 201))
	require.ErrorIs(t, err, repository.ErrInvalidInput)
	require.Empty(t, d.ids)

	for _, status := range []domain.InflightStatus{domain.InflightComplete, domain.InflightPartial} {
		t.Run("deadline/"+string(status), func(t *testing.T) {
			// Both reads start fresh. Only the second reaches the original deadline in PG.
			deadline := now.Add(50 * time.Millisecond)
			snap = domain.NewInflightSnapshot(snap.Generation()+1, deadline, status, nil,
				map[int64]int64{legacy: 4}, map[int64]int64{mineB: 3})
			returned := deadline.Add(-time.Nanosecond)
			d.afterRead = func() { now = returned }
			fresh := checkPage(t, "", status, legacy, mine, blank)
			require.Equal(t, returned, now)
			require.Len(t, fresh, 3)
			require.Equal(t, new(int64(4)), fresh[0].Concurrency)
			require.Equal(t, new(int64(3)), fresh[1].Concurrency)
			if status == domain.InflightComplete {
				require.Equal(t, new(int64(0)), fresh[2].Concurrency)
			} else {
				require.Nil(t, fresh[2].Concurrency)
			}

			returned = deadline
			late := checkPage(t, "", domain.InflightUnavailable, legacy, mine, blank)
			require.Equal(t, deadline, now)
			require.Len(t, late, 3)
			require.Equal(t, &mine, late[1].ID)
			require.Equal(t, new(2), late[1].ErrCount)
		})
	}
}

// A duplicate binding is impossible with the database constraints. Even if
// a store returned such a page, it must not display the same slots twice.
type conflictingResources struct{ *fakeStore }

func (c conflictingResources) ListAccountResources(context.Context, []int64) (map[int64]repository.AccountResource, error) {
	r := repository.AccountResource{TemplateID: 1, CredentialType: credential.TypeCodexPAT, BindingID: 9}
	return map[int64]repository.AccountResource{1: r, 2: r}, nil
}

func TestReentryInflightContradictoryPage(t *testing.T) {
	s := service.New(service.Deps{Store: conflictingResources{newFakeStore()}, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes})
	tpl := &domain.Template{ID: 1, CredentialType: credential.TypeCodexPAT}
	rows := []*service.AccountView{
		{Account: &domain.Account{ID: 1, TemplateID: 1, Template: tpl}},
		{Account: &domain.Account{ID: 2, TemplateID: 1, Template: tpl}},
	}
	snap := domain.NewInflightSnapshot(1, time.Date(2026, 8, 9, 13, 0, 0, 0, time.UTC), domain.InflightComplete, nil, nil, map[int64]int64{9: 2})
	require.Equal(t, domain.InflightUnavailable, s.GetAccountInflight(t.Context(), rows, snap))
	require.Nil(t, rows[0].Concurrency)
	require.Nil(t, rows[1].Concurrency)
	require.EqualValues(t, 2, snap.AccountTotal())
}
