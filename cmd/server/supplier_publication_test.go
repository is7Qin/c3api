// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"context"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/invalidate"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/supplier"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

func TestSupplierPublicationFallback(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		sched, clients := &recSched2{}, &recClients2{}
		snap := supplier.NewSupplierSnapshot(time.Minute)
		var loader *supplier.ViewLoader
		if enabled {
			loader = supplier.NewViewLoader(supplier.ViewConfig{}, fakeViewStore{}, snap, nil)
		}
		inv := invalidate.New(invalidate.Config{Window: time.Millisecond, Sched: sched, Clients: clients, SupplierView: supplierViewReloader(loader)})
		d := &dispatcher{inv: inv}
		ch, err := notify.Unmarshal(notify.Marshal(notify.Change{SupplierView: true, Groups: make([]int64, 4000)}))
		require.NoError(t, err)
		d.Apply(t.Context(), ch)
		require.Nil(t, snap.Load(), "listener performed a synchronous load")
		require.NoError(t, inv.Start(t.Context()))
		waitFlush(t, func() bool { return clients.calls() == 1 })
		full, groups := sched.counts()
		require.Equal(t, 1, full)
		require.Empty(t, groups)
		require.Equal(t, enabled, snap.Load() != nil)
		old := snap.Load()
		legacy, err := notify.Unmarshal([]byte(`{"v":1,"groups":[3]}`))
		require.NoError(t, err)
		d.Apply(t.Context(), legacy)
		waitFlush(t, func() bool { _, groups := sched.counts(); return len(groups) == 1 })
		require.Same(t, old, snap.Load(), "legacy routing-only notify must not reload finance")
	}
}

// TestSupplierPublication 只等路由视图换代，不轮询 Select，也不启动财务周期刷新。
func TestSupplierPublication(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithoutMigrate(ctx, entsql.OpenDB(dialect.Postgres, db), pool)
	require.NoError(t, err)
	owner := func(email string) int64 {
		u, err := repos.CreateUser(ctx, &domain.User{Email: email, PasswordHash: "fixture", Role: domain.RoleSupplier,
			Status: domain.UserStatusActive, MaxConcurrency: 8})
		require.NoError(t, err)
		return u.ID
	}
	first, second := owner("first@example.com"), owner("second@example.com")
	group, err := repos.CreateGroup(ctx, &domain.Group{Name: "group", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000})
	require.NoError(t, err)
	tpl, err := repos.CreateTemplate(ctx, &domain.Template{Name: "chat", CredentialType: credential.TypeAPIKey,
		BaseURL: "http://example.invalid", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}, Models: []string{"m"}, ModelMapping: domain.ModelMapping{}})
	require.NoError(t, err)
	type replica struct {
		svc     *service.Service
		sched   *scheduler.Scheduler
		finance *supplier.SupplierSnapshot
		clients *recClients2
	}
	start := func(src string) replica {
		snap := supplier.NewSupplierSnapshot(time.Minute)
		loader := supplier.NewViewLoader(supplier.ViewConfig{}, repos.SupplierRepo(repository.SupplierRepoConfig{ShareBpDefault: 7500}), snap, nil)
		require.True(t, loader.LoadOnce(ctx))
		sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour}, repos.Groups, rule.New(rule.Config{}, repos.Rules, nil, nil, nil), nil, nil, nil, nil)
		sched.SetSupplierAdmission(snap)
		require.NoError(t, sched.Start(ctx, &scheduler.CompilerSources{}))
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			require.NoError(t, sched.Close(closeCtx))
		})
		require.NoError(t, sched.InvalidateAllSync())
		clients := &recClients2{}
		inv := invalidate.New(invalidate.Config{Window: time.Millisecond, Sched: sched, Clients: clients, SupplierView: supplierViewReloader(loader)})
		require.NoError(t, inv.Start(ctx))
		svc := service.New(service.Deps{Store: repos, Scheduler: sched, Invalidate: inv, Publisher: notify.NewPublisher(pool, src, nil),
			SupplierViewReload: supplierViewReloader(loader), EmailCodeStore: testEmailCodes})
		listener := notify.NewListener(notify.ListenerConfig{DSN: dsn, Src: src, Dispatcher: &dispatcher{inv: inv, svc: svc}})
		require.NoError(t, listener.Start(ctx))
		t.Cleanup(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			require.NoError(t, listener.Close(closeCtx))
		})
		waitFlush(t, func() bool { return listener.Stats().(notify.ListenerStats).Ready })
		return replica{svc, sched, snap, clients}
	}
	a, b := start("a"), start("b")
	acc, err := a.svc.CreateAccount(ctx, repository.AccountPatch{Name: new("owned"), TemplateID: &tpl.ID, UpstreamKey: new("fixture"),
		GroupIDs: &[]int64{group.ID}, MaxConcurrency: new(8), SupplierUserID: &first})
	require.NoError(t, err)
	check := func(r replica, uid, revision int64) *scheduler.Selection {
		t.Helper()
		waitFlush(t, func() bool {
			row, ok := r.sched.ProbeAccount(acc.ID)
			return ok && row.SupplierUserID == uid && row.Enabled && r.sched.View().DecisionView() != nil
		})
		sel, err := r.sched.Select(group.ID, domain.FormatOpenAIChat, "m")
		require.NoError(t, err, "first reservation on each replica after route publication")
		t.Cleanup(sel.Handle.Release)
		require.Equal(t, acc.ID, sel.AccountID)
		require.Equal(t, revision, r.finance.Load().Revision(), "one reload per ownership write, including self-notify suppression")
		want := domain.SupplierFinance{}
		if uid != 0 {
			want = domain.SupplierFinance{Ready: true, UID: uid, Bp: 7500, Rev: revision}
		}
		require.Equal(t, want, sel.SupplierFinance)
		return sel
	}
	oldA := check(a, first, 2)
	oldB := check(b, first, 2)
	_, err = b.svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{SupplierUserID: &second, UpstreamKey: new("replacement")}, nil)
	require.NoError(t, err)
	for _, r := range []replica{a, b} {
		check(r, second, 3)
		// 客户端失效在路由失效之后，首次选号不得等它完成。
		waitFlush(t, func() bool { return r.clients.calls() == 1 })
	}
	_, err = a.svc.UpdateAccountsBatch(ctx, []int64{acc.ID}, repository.AccountPatch{SupplierUserID: new(int64(0))})
	require.NoError(t, err)
	for _, r := range []replica{a, b} {
		check(r, 0, 4)
	}
	for _, old := range []*scheduler.Selection{oldA, oldB} {
		require.Equal(t, domain.SupplierFinance{Ready: true, UID: first, Bp: 7500, Rev: 2}, old.SupplierFinance, "in-flight lease changed owner")
	}
	// 仅让隔离库中的财务查询失败：两端仍须收到新路由，但不得按平台自有放行。
	_, err = pool.Exec(ctx, `ALTER TABLE supplier_balances RENAME TO paused_balances`)
	require.NoError(t, err)
	_, err = a.svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{SupplierUserID: &second}, nil)
	require.NoError(t, err)
	for _, r := range []replica{a, b} {
		waitFlush(t, func() bool {
			row, ok := r.sched.ProbeAccount(acc.ID)
			return ok && row.Enabled && row.SupplierUserID == second
		})
		require.Equal(t, int64(4), r.finance.Load().Revision())
		_, err := r.sched.Select(group.ID, domain.FormatOpenAIChat, "m")
		require.Error(t, err, "ownership mismatch must fail closed")
	}
	_, err = pool.Exec(ctx, `ALTER TABLE paused_balances RENAME TO supplier_balances`)
	require.NoError(t, err)
	_, err = b.svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{SupplierUserID: &first, Enabled: new(false)}, nil)
	require.NoError(t, err)
	for _, r := range []replica{a, b} {
		waitFlush(t, func() bool {
			row, ok := r.sched.ProbeAccount(acc.ID)
			return ok && !row.Enabled && row.SupplierUserID == first
		})
		_, err := r.sched.Select(group.ID, domain.FormatOpenAIChat, "m")
		require.Error(t, err)
		uid, ok := r.finance.Load().Owner(acc.ID)
		require.True(t, ok, "disabled accounts are still owned")
		require.Equal(t, first, uid)
	}
	require.NoError(t, a.svc.DeleteAccount(ctx, acc.ID))
	for _, r := range []replica{a, b} {
		waitFlush(t, func() bool { _, ok := r.sched.ProbeAccount(acc.ID); return !ok })
		_, owned := r.finance.Load().Owner(acc.ID)
		require.False(t, owned)
		require.Equal(t, int64(6), r.finance.Load().Revision())
		waitFlush(t, func() bool { return r.clients.calls() == 2 }) // 已编组的终止也换代客户端。
	}
	// 无组也必须广播。批量删除两条未分组账号，只换代一次。
	var ids []int64
	for _, name := range []string{"x", "y"} {
		item, err := a.svc.CreateAccount(ctx, repository.AccountPatch{Name: &name, TemplateID: &tpl.ID, UpstreamKey: new("fixture"), SupplierUserID: &first})
		require.NoError(t, err)
		ids = append(ids, item.ID)
		waitFlush(t, func() bool { uid, _ := b.finance.Load().Owner(item.ID); return uid == first })
	}
	require.NoError(t, b.svc.DeleteAccountsBatch(ctx, ids))
	for _, r := range []replica{a, b} {
		waitFlush(t, func() bool { return r.finance.Load().Revision() == 9 && r.clients.calls() == 3 })
		for _, id := range ids {
			_, owned := r.finance.Load().Owner(id)
			require.False(t, owned)
		}
	}
}
