// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

// 未装配观测器不能把本机计数当成集群值；空榜必须是 []，列表未知数不能是 null 或 0。
func TestInflightResponses(t *testing.T) {
	store := newFakeStore()
	store.accs[1] = &domain.Account{ID: 1, Name: "local"}
	sched := stubSched{rt: []scheduler.AccountRuntime{{AccountID: 1, Enabled: true, Concurrency: 4, MaxConcurrency: 8}}}
	_, get := overviewPGRouter(t, store, sched, OpsOptions{})
	for _, path := range []string{"users-top", "overview", "accounts"} {
		t.Run(path, func(t *testing.T) {
			w := get("GET", "/api/admin/"+path)
			require.Equal(t, http.StatusOK, w.Code)
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			switch path {
			case "users-top":
				require.JSONEq(t, `{"inflight_status":"unavailable","users":[],"other_concurrency":0}`, w.Body.String())
			case "overview":
				require.JSONEq(t, `{"inflight_status":"unavailable","active":1,"disabled":0,"failed":0,"concurrency":0,"max_concurrency":8}`, string(body["accounts"]))
			case "accounts":
				require.Equal(t, `"unavailable"`, string(body["inflight_status"]))
				require.NotContains(t, string(body["rows"]), `"concurrency"`)
			}
		})
	}
}

func TestPGInflightAccountScope(t *testing.T) {
	repos, _ := probePGBase(t)
	tpl := probePGTemplate(t, repos)
	owner := probePGUser(t, repos, "owner@example.com")
	other := probePGUser(t, repos, "other@example.com")
	first := probePGAccount(t, repos, tpl.ID, owner.ID, "first")
	foreign := probePGAccount(t, repos, tpl.ID, other.ID, "foreign")
	last := probePGAccount(t, repos, tpl.ID, owner.ID, "last")
	const diagnostic = "private transport diagnostic"
	at := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	require.NoError(t, repos.Accounts.FailAccountCAS(t.Context(), first.ID, first.IdentityRevision, first.FailureEpoch, domain.FailureSourceRule, at, diagnostic))
	sched := stubSched{rt: []scheduler.AccountRuntime{{AccountID: first.ID, Concurrency: 4, ErrRate: 0.5, ErrCount: 3}}}
	until := at.Add(2 * time.Second)
	snap := domain.NewInflightSnapshot(1, until, domain.InflightComplete, nil, map[int64]int64{first.ID: 7, foreign.ID: 13}, nil)
	reads := 0
	api, admin := overviewPGRouter(t, repos, sched, OpsOptions{Inflight: func(context.Context) domain.InflightSnapshot {
		reads++
		return snap
	}})
	api.now = func() time.Time { return at }
	iss := auth.NewIssuer("supplier-scope-test")
	supplier := NewSupplierSurface(api, iss, pgUserStatus{repos})
	token, err := iss.Issue(owner.ID, owner.Email, string(owner.Role), 0)
	require.NoError(t, err)
	const suffix = "/accounts?sort=id&order=asc"
	denied := httptest.NewRecorder()
	supplier.ServeHTTP(denied, httptest.NewRequest("GET", SupplierSurfaceBaseURL+suffix, nil))
	require.Equal(t, http.StatusUnauthorized, denied.Code)
	require.Equal(t, http.StatusBadRequest, admin("GET", "/api/admin/accounts?group_id=-1").Code)
	require.Zero(t, reads, "鉴权和列表校验失败时不读集群观测")
	page := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", SupplierSurfaceBaseURL+suffix+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		before := reads
		supplier.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, before+1, reads, "每页只读一次")
		require.NotContains(t, w.Body.String(), diagnostic)
		require.NotContains(t, w.Body.String(), foreign.Name)
		return w
	}
	w := admin("GET", "/api/admin"+suffix)
	require.Equal(t, http.StatusOK, w.Code)
	var all AccountListResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &all))
	require.Equal(t, 1, reads)
	require.Equal(t, "complete", string(all.InflightStatus))
	require.EqualValues(t, 3, all.Total)
	require.Len(t, all.Rows, 3)
	require.Equal(t, new(diagnostic), all.Rows[0].LastError)
	require.Equal(t, new(int64(7)), all.Rows[0].Concurrency)
	require.Equal(t, new(int64(13)), all.Rows[1].Concurrency)
	require.Equal(t, new(int64(0)), all.Rows[2].Concurrency)
	var own AccountListResponse
	require.NoError(t, json.Unmarshal(page("").Body.Bytes(), &own))
	require.Equal(t, "complete", string(own.InflightStatus))
	require.EqualValues(t, 2, own.Total)
	require.Len(t, own.Rows, 2)
	require.Equal(t, &first.ID, own.Rows[0].ID)
	require.Equal(t, &last.ID, own.Rows[1].ID)
	require.Equal(t, new(int64(7)), own.Rows[0].Concurrency)
	require.Equal(t, new(int64(0)), own.Rows[1].Concurrency)
	require.Equal(t, new(0.5), own.Rows[0].ErrRate)
	require.Equal(t, new(3), own.Rows[0].ErrCount)
	require.Equal(t, new(8), own.Rows[0].MaxConcurrency)
	snap = domain.NewInflightSnapshot(2, until, domain.InflightPartial, nil, map[int64]int64{first.ID: 2, foreign.ID: 13}, nil)
	var partial AccountListResponse
	require.NoError(t, json.Unmarshal(page("").Body.Bytes(), &partial))
	require.Equal(t, "partial", string(partial.InflightStatus))
	require.Len(t, partial.Rows, 2)
	require.Equal(t, new(int64(2)), partial.Rows[0].Concurrency)
	require.Nil(t, partial.Rows[1].Concurrency)
	w = page("&limit=1&offset=1")
	var next AccountListResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &next))
	require.EqualValues(t, 2, next.Total)
	require.Len(t, next.Rows, 1)
	require.Equal(t, &last.ID, next.Rows[0].ID)
	require.NotContains(t, w.Body.String(), `"concurrency"`)

	snap = domain.NewInflightSnapshot(3, until, domain.InflightUnavailable, nil, nil, nil)
	w = page("")
	require.Contains(t, w.Body.String(), `"inflight_status":"unavailable"`)
	require.NotContains(t, w.Body.String(), `"concurrency"`)
}
