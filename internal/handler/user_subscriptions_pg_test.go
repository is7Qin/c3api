// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// 在真实驱动处记账：不能只数 service 调用，批读内部也可能退化成逐行查询。
type subscriptionReadDriver struct {
	dialect.Driver
	queries    []string
	failAt     int
	afterQuery func(string)
}

// 事务内外共用同一记账与屏障；只包 Driver.Query 会漏掉 Tx.Query。
func (d *subscriptionReadDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &subscriptionReadTx{Tx: tx, driver: d}, nil
}

type subscriptionReadTx struct {
	dialect.Tx
	driver *subscriptionReadDriver
}

func (tx *subscriptionReadTx) Query(ctx context.Context, query string, args, v any) error {
	return tx.driver.query(ctx, tx.Tx, query, args, v)
}

func (d *subscriptionReadDriver) Query(ctx context.Context, query string, args, v any) error {
	return d.query(ctx, d.Driver, query, args, v)
}

func (d *subscriptionReadDriver) query(ctx context.Context, conn dialect.ExecQuerier, query string, args, v any) error {
	d.queries = append(d.queries, query)
	if len(d.queries) == d.failAt {
		return context.Canceled
	}
	err := conn.Query(ctx, query, args, v)
	if err == nil && d.afterQuery != nil {
		d.afterQuery(query)
	}
	return err
}

func TestUserSubscriptionPagePG(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.OpenPool(t, pgtest.Clone(t))
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	driver := &subscriptionReadDriver{Driver: entsql.OpenDB(dialect.Postgres, db)}
	r, err := repository.NewWithPG(ctx, driver, false, pool)
	require.NoError(t, err)
	_, err = r.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	snap := settingssnap.New(r, nil)
	require.NoError(t, snap.Load(ctx))
	svc := service.New(service.Deps{Store: r, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Auth: &fakeKeys{}, EmailCodeStore: testEmailCodes, SettingsSnapshot: snap})
	issuer := auth.NewIssuer("test-secret")
	router := userapi.Router(svc, issuer, mgmtUsers{}, nil, nil, userapi.Features{})
	user := func(email string) (int64, string) {
		u, err := r.CreateUser(ctx, &domain.User{Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive})
		require.NoError(t, err)
		token, err := issuer.Issue(u.ID, email, string(u.Role), u.TokenVersion)
		require.NoError(t, err)
		return u.ID, "Bearer " + token
	}
	uid, mine := user("own@example.invalid")
	otherID, other := user("other@example.invalid")
	p, err := svc.CreateSubscriptionPlan(ctx, subServicePlanInput("page", 10, 5, true))
	require.NoError(t, err)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 30)
	seed := func(owner int64) int64 {
		s, err := r.CreateSubscription(ctx, &domain.Subscription{UserID: owner, PlanID: p.ID,
			PeriodKind: p.PeriodKind, PeriodCount: p.PeriodCount, Price: p.Price, Allowance: p.Allowance,
			Status: domain.SubscriptionStatusExpired, Source: domain.SubscriptionSourcePurchase,
			StartedAt: start, AnchorDay: 1, PeriodStart: start, PeriodEnd: end})
		require.NoError(t, err)
		return s.ID
	}
	ids := make([]int64, 21)
	for i := range ids {
		ids[i] = seed(uid)
	}
	foreign := seed(otherID)
	driver.queries = nil
	_, _, err = svc.ListUserSubscriptions(ctx, 0, 20, 0)
	require.ErrorIs(t, err, service.ErrInvalidInput)
	require.Empty(t, driver.queries, "0 在管理面表示全部，用户面不得下查")
	page := func(t *testing.T, token, query string, total int64, n, budget int) []userapi.UserSubscription {
		t.Helper()
		driver.queries = nil
		code, body := doUser(router, token, http.MethodGet, "/subscriptions"+query, "")
		require.Equal(t, http.StatusOK, code, body)
		var out userapi.UserSubscriptionList
		require.NoError(t, json.Unmarshal([]byte(body), &out))
		require.Equal(t, total, out.Total)
		require.NotNil(t, out.Items)
		require.Len(t, out.Items, n)
		require.NotEmpty(t, driver.queries)
		require.LessOrEqual(t, len(driver.queries), budget, "query=%s", query)
		for _, sql := range driver.queries {
			require.NotContains(t, sql, "subscription_events")
			require.NotContains(t, sql, "subscription_plans")
			require.NotContains(t, sql, "FOR UPDATE")
			if strings.Contains(query, "cycles_") && strings.Contains(sql, "subscription_cycles") {
				require.Contains(t, sql, "LIMIT")
				require.Contains(t, sql, "OFFSET")
			}
		}
		return out.Items
	}
	for _, item := range page(t, mine, "?page_size=20", 21, 20, 3) {
		require.NotNil(t, item.Cycles)
		require.Empty(t, item.Cycles)
		require.Nil(t, item.Grant)
	}

	grant := func(owner int64) int64 {
		id, err := r.CreateTempBalanceReturningID(ctx, owner, domain.MoneyUnitsPerUSD, &end, nil)
		require.NoError(t, err)
		return id
	}
	cycle := func(subID int64, slot, segment int, grantID int64) int64 {
		id, ok, err := r.InsertCycle(ctx, &domain.SubscriptionCycle{SubscriptionID: subID, CycleIndex: slot, Segment: segment,
			PlanID: p.ID, PeriodKind: p.PeriodKind, PeriodCount: p.PeriodCount, Price: p.Price, Allowance: p.Allowance,
			PeriodStart: start, PeriodEnd: end, GrantedAmount: p.Allowance, ProrationBP: 10000})
		require.NoError(t, err)
		require.True(t, ok)
		if grantID != 0 {
			require.NoError(t, r.SetCycleGrant(ctx, id, grantID))
		}
		return id
	}
	// 插入序与发放序不同；更晚的已收口段和无关联段不能盖掉最近的未收口授信。
	current, second, theirs := grant(uid), grant(uid), grant(otherID)
	cycle(ids[20], 1, 1, current)
	cycle(ids[20], 1, 0, grant(uid))
	cycle(ids[20], 3, 0, 0)
	_, err = r.SetCycleSettled(ctx, cycle(ids[20], 2, 0, grant(uid)), domain.SubscriptionCloseReasonExpire, 0)
	require.NoError(t, err)
	cycle(ids[1], 0, 0, second) // 中间多行无周期，授信仍须回到原订阅。
	cycle(foreign, 0, 0, theirs)
	// 授信关联不是外键。缺行或归属不符时，不得回退到早先的授信。
	cycle(ids[18], 0, 0, grant(uid))
	cycle(ids[18], 1, 0, 777777777)
	cycle(ids[17], 0, 0, grant(uid))
	cycle(ids[17], 1, 0, theirs)

	rows := page(t, mine, "", 21, 20, 4)
	for i, row := range rows {
		require.Equal(t, ids[20-i], row.Subscription.Id)
		require.Equal(t, uid, row.Subscription.UserId)
		for _, c := range row.Cycles {
			require.Equal(t, row.Subscription.Id, c.SubscriptionId)
		}
	}
	require.Len(t, rows[0].Cycles, 4)
	for i, slot := range []int{1, 1, 2, 3} {
		require.Equal(t, slot, rows[0].Cycles[i].CycleIndex)
	}
	require.Equal(t, 1, rows[0].Cycles[1].Segment)
	require.NotNil(t, rows[0].Cycles[2].SettledAt)
	require.NotNil(t, rows[0].Grant)
	require.Equal(t, current, rows[0].Grant.TempBalanceId)
	require.Equal(t, 1.0, rows[0].Grant.AmountUsd)
	require.Nil(t, rows[1].Grant)
	require.NotNil(t, rows[19].Grant)
	require.Equal(t, second, rows[19].Grant.TempBalanceId)
	require.Nil(t, rows[2].Grant)
	require.Nil(t, rows[3].Grant)
	// 任一读取出错都不能返回残页或谎报空余额。
	for i := range len(driver.queries) {
		driver.queries, driver.failAt = nil, i+1
		code, _ := doUser(router, mine, http.MethodGet, "/subscriptions", "")
		require.Equal(t, http.StatusInternalServerError, code, "read %d", i+1)
	}
	driver.failAt = 0
	last := page(t, mine, "?page=2", 21, 1, 3)[0]
	require.Equal(t, ids[0], last.Subscription.Id)
	require.Empty(t, last.Cycles)
	require.Nil(t, last.Grant)
	page(t, mine, "?page=3", 21, 0, 2)
	row := page(t, other, "", 1, 1, 4)[0]
	require.Equal(t, foreign, row.Subscription.Id)
	require.NotNil(t, row.Grant)
	require.Equal(t, theirs, row.Grant.TempBalanceId)

	latest := cycle(ids[20], 3, 1, 0)
	cycle(ids[16], 0, 0, 0)
	_, err = pool.Exec(ctx, `INSERT INTO subscription_events(subscription_id, cycle_index, action, actor_kind)
		SELECT $1, n, 'cycle_skipped', 'worker' FROM generate_series(1,107) n ORDER BY n`, ids[20])
	require.NoError(t, err)
	admin := &subAdminHarness{api: New(svc)}
	detail := func(t *testing.T, id int64, query string) SubscriptionDetail {
		t.Helper()
		rec := admin.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d%s", id, query), "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"open_cycle":`)
		var got SubscriptionDetail
		decodeInto(t, rec, &got)
		require.NotNil(t, got.Cycles)
		require.NotNil(t, got.Events)
		return got
	}
	// 升级走另一连接，不计入读请求的查询预算。
	writer, err := repository.NewWithoutMigrate(ctx, driver.Driver, pool)
	require.NoError(t, err)
	for i, table := range []string{"subscriptions", "subscription_cycles"} {
		upgradeAfterRead := func(t *testing.T, id, oldCycle, oldGrant, newGrant int64) {
			t.Helper()
			next, err := r.GetCycle(ctx, id, 0, 0)
			require.NoError(t, err)
			require.NotNil(t, next)
			next.Segment++
			// 订阅行（不是列表 count）或历史页已读，等另一连接原子换段再继续。
			driver.afterQuery = func(sql string) {
				if !strings.Contains(sql, "FROM public."+table+" ") || strings.HasPrefix(sql, "SELECT count(*)") {
					return
				}
				driver.afterQuery = nil
				require.NoError(t, writer.WithTx(ctx, func(tx repository.TxStore) error {
					_, err := tx.SetCycleSettled(ctx, oldCycle, domain.SubscriptionCloseReasonUpgrade, domain.MoneyUnitsPerUSD)
					require.NoError(t, err)
					require.NoError(t, tx.ZeroTempBalance(ctx, oldGrant))
					newCycle, inserted, err := tx.InsertCycle(ctx, next)
					require.NoError(t, err)
					require.True(t, inserted)
					require.NoError(t, tx.SetCycleGrant(ctx, newCycle, newGrant))
					require.NoError(t, tx.SetAutoRenew(ctx, id, true))
					return tx.InsertEvent(ctx, &domain.SubscriptionEvent{SubscriptionID: id,
						Action: domain.SubscriptionEventCycleOverride, ActorKind: domain.SubscriptionActorAdmin})
				}))
			}
		}
		t.Run("user snapshot across upgrade after "+table, func(t *testing.T) {
			id := ids[12-i]
			oldGrant, newGrant := grant(uid), grant(uid)
			oldCycle := cycle(id, 0, 0, oldGrant)
			query := fmt.Sprintf("?subscription_id=%d&cycles_limit=1", id)
			read := func() userapi.UserSubscription { return page(t, mine, query, 1, 1, 4)[0] }
			before := read()
			require.False(t, before.Subscription.AutoRenew)
			require.Len(t, before.Cycles, 1)
			require.Equal(t, oldCycle, before.Cycles[0].Id)
			require.NotNil(t, before.Grant)
			require.Equal(t, oldGrant, before.Grant.TempBalanceId)
			require.Equal(t, 1.0, before.Grant.AmountUsd)
			upgradeAfterRead(t, id, oldCycle, oldGrant, newGrant)
			got := read()
			require.Nil(t, driver.afterQuery, "snapshot barrier not reached")
			fresh := read()
			require.True(t, fresh.Subscription.AutoRenew)
			require.Equal(t, new(int64(2)), fresh.CyclesTotal)
			require.Len(t, fresh.Cycles, 1)
			require.Equal(t, 1, fresh.Cycles[0].Segment)
			require.NotNil(t, fresh.Grant)
			require.Equal(t, newGrant, fresh.Grant.TempBalanceId)
			require.Equal(t, before, got, "one response must not mix segments or grants")
		})
		t.Run("admin snapshot across upgrade after "+table, func(t *testing.T) {
			const query = "?cycles_limit=1"
			id := ids[14-i]
			oldGrant, newGrant := grant(uid), grant(uid)
			oldCycle := cycle(id, 0, 0, oldGrant)
			before := detail(t, id, query)
			require.NotNil(t, before.OpenCycle)
			require.Equal(t, oldCycle, before.OpenCycle.Id)
			require.NotNil(t, before.Grant)
			require.Equal(t, oldGrant, before.Grant.TempBalanceId)
			require.Equal(t, 1.0, before.Grant.AmountUsd)
			upgradeAfterRead(t, id, oldCycle, oldGrant, newGrant)
			got := detail(t, id, query)
			require.Nil(t, driver.afterQuery, "snapshot barrier not reached")
			require.Equal(t, before, got, "one response must not mix segments or grants")
			fresh := detail(t, id, query)
			require.True(t, fresh.Subscription.AutoRenew)
			require.EqualValues(t, 1, fresh.EventsTotal)
			require.EqualValues(t, 2, fresh.CyclesTotal)
			require.NotNil(t, fresh.OpenCycle)
			require.Equal(t, 1, fresh.OpenCycle.Segment)
			require.NotNil(t, fresh.Grant)
			require.Equal(t, newGrant, fresh.Grant.TempBalanceId)
		})
	}
	t.Run("admin retained histories", func(t *testing.T) {
		legacy := detail(t, ids[20], "")
		require.Len(t, legacy.Cycles, 5)
		require.Equal(t, 0, legacy.Cycles[0].Segment)
		require.Len(t, legacy.Events, 100)
		require.EqualValues(t, 107, legacy.EventsTotal)
		got := detail(t, ids[20], "?cycles_limit=1&cycles_offset=4&events_limit=3&events_offset=101")
		require.Len(t, got.Cycles, 1)
		require.Equal(t, legacy.Cycles[0].Id, got.Cycles[0].Id)
		require.Len(t, got.Events, 3)
		for i, e := range got.Events {
			require.NotNil(t, e.CycleIndex)
			require.Equal(t, 6-i, *e.CycleIndex)
		}
		require.NotNil(t, got.Grant)
		require.Equal(t, current, got.Grant.TempBalanceId)
		first := detail(t, ids[20], "?cycles_limit=1")
		require.Len(t, first.Cycles, 1)
		require.Equal(t, latest, first.Cycles[0].Id)
		require.Len(t, first.Events, 20)
		tail := detail(t, ids[20], "?cycles_offset=999&events_offset=999")
		require.Empty(t, tail.Cycles)
		require.Empty(t, tail.Events)
		for _, view := range []SubscriptionDetail{legacy, got, first, tail} {
			require.EqualValues(t, 5, view.CyclesTotal)
			require.EqualValues(t, 107, view.EventsTotal)
			require.NotNil(t, view.OpenCycle)
			require.Equal(t, latest, view.OpenCycle.Id)
			require.Nil(t, view.OpenCycle.GrantTempBalanceId)
		}
		empty := detail(t, ids[19], "?events_limit=100")
		require.Nil(t, empty.OpenCycle)
		require.Zero(t, empty.EventsTotal)
		require.Zero(t, empty.CyclesTotal)
		require.NotNil(t, tail.Grant)
		require.Equal(t, current, tail.Grant.TempBalanceId)
		require.Nil(t, detail(t, ids[18], "?cycles_offset=1").Grant)
		require.Nil(t, detail(t, ids[17], "?cycles_offset=1").Grant)
		require.Nil(t, detail(t, ids[16], "?cycles_limit=1").Grant)
	})
	for i := range 22 {
		cycle(ids[15], i, 0, 0)
	}
	_, err = r.SetCycleSettled(ctx, cycle(ids[15], 22, 0, grant(uid)), domain.SubscriptionCloseReasonExpire, 0)
	require.NoError(t, err)
	t.Run("offset alone enables default bounded history", func(t *testing.T) {
		got := detail(t, ids[15], "?events_offset=0")
		require.Len(t, got.Cycles, 20)
		require.EqualValues(t, 23, got.CyclesTotal)
		require.Equal(t, 22, got.Cycles[0].CycleIndex)
		require.NotNil(t, got.OpenCycle)
		require.Equal(t, 21, got.OpenCycle.CycleIndex)
		require.Nil(t, got.Grant)
		q := fmt.Sprintf("?subscription_id=%d", ids[15])
		legacy := page(t, mine, q, 1, 1, 3)[0]
		require.Len(t, legacy.Cycles, 23)
		require.Nil(t, legacy.CyclesTotal)
		require.Equal(t, 0, legacy.Cycles[0].CycleIndex)
		first := page(t, mine, q+"&cycles_offset=0", 1, 1, 3)[0]
		require.Len(t, first.Cycles, 20)
		require.Equal(t, 22, first.Cycles[0].CycleIndex)
		tail := page(t, mine, q+"&cycles_offset=20", 1, 1, 3)[0]
		require.Equal(t, new(int64(23)), tail.CyclesTotal)
		require.Len(t, tail.Cycles, 3)
		require.Equal(t, 0, tail.Cycles[2].CycleIndex)
	})
	t.Run("user bounded batch", func(t *testing.T) {
		const q = "?cycles_limit=1"
		items := page(t, mine, q, 21, 20, 4)
		require.Len(t, items[0].Cycles, 1)
		require.Equal(t, latest, items[0].Cycles[0].Id)
		require.NotNil(t, items[0].Grant)
		require.Equal(t, current, items[0].Grant.TempBalanceId)
		require.Nil(t, items[2].Grant, "missing latest grant: no fallback")
		require.Nil(t, items[3].Grant, "foreign latest grant: no fallback")
		require.Nil(t, items[4].Grant, "unlinked")
		require.Equal(t, new(int64(5)), items[0].CyclesTotal)
		require.Equal(t, new(int64(0)), items[1].CyclesTotal)
		require.Equal(t, new(int64(1)), items[19].CyclesTotal)
		require.Len(t, items[19].Cycles, 1)
		require.NotNil(t, items[19].Grant)
		require.Equal(t, second, items[19].Grant.TempBalanceId)
		for i := range len(driver.queries) {
			driver.queries, driver.failAt = nil, i+1
			code, _ := doUser(router, mine, http.MethodGet, "/subscriptions"+q, "")
			driver.failAt = 0
			require.Equal(t, http.StatusInternalServerError, code, "read %d", i+1)
		}
	})
	t.Run("one scoped history", func(t *testing.T) {
		q := fmt.Sprintf("?page=1&page_size=1&subscription_id=%d&cycles_limit=2", ids[20])
		item := page(t, mine, q+"&cycles_offset=3", 1, 1, 4)[0]
		require.Len(t, item.Cycles, 2)
		require.Equal(t, 1, item.Cycles[0].CycleIndex)
		require.Equal(t, 1, item.Cycles[0].Segment)
		require.Equal(t, 0, item.Cycles[1].Segment)
		tail := page(t, mine, q+"&cycles_offset=99", 1, 1, 4)[0]
		require.NotNil(t, tail.Cycles)
		require.Equal(t, new(int64(5)), tail.CyclesTotal)
		require.Empty(t, tail.Cycles)
		require.NotNil(t, tail.Grant)
		require.Equal(t, current, tail.Grant.TempBalanceId)
		page(t, other, q, 0, 0, 2)
		page(t, mine, "?subscription_id=9999999", 0, 0, 2)
		page(t, mine, fmt.Sprintf("?subscription_id=%d&cycles_limit=1", ids[16]), 1, 1, 3)
		page(t, mine, "?cycles_offset=0&page=3", 21, 0, 2)
	})
	t.Run("catalog active behind twenty terminal subscriptions", func(t *testing.T) {
		require.NoError(t, r.UpdateSubscriptionStatus(ctx, ids[0], domain.SubscriptionStatusActive))
		require.NoError(t, r.UpdateSubscriptionStatus(ctx, foreign, domain.SubscriptionStatusGrace))
		const q = "?page=1&page_size=1&active_only=true&cycles_limit=1"
		require.Equal(t, ids[0], page(t, mine, q, 1, 1, 3)[0].Subscription.Id)
		require.Equal(t, foreign, page(t, other, q, 1, 1, 4)[0].Subscription.Id)
		page(t, mine, q+fmt.Sprintf("&subscription_id=%d", ids[20]), 0, 0, 2)
		page(t, mine, "?active_only=false&page_size=1&cycles_limit=1", 21, 1, 4)
	})
	t.Run("invalid windows rejected before reads", func(t *testing.T) {
		for _, query := range []string{"cycles_limit=0", "cycles_limit=101", "cycles_offset=-1", "subscription_id=0", "subscription_id=-1"} {
			driver.queries = nil
			code, _ := doUser(router, mine, http.MethodGet, "/subscriptions?"+query, "")
			require.Equal(t, http.StatusBadRequest, code, query)
			require.Empty(t, driver.queries)
		}
		for _, query := range []string{"cycles_limit=0", "cycles_limit=101", "cycles_offset=-1", "events_limit=0", "events_limit=101", "events_offset=-1"} {
			driver.queries = nil
			rec := admin.do(t, http.MethodGet, fmt.Sprintf("/api/admin/subscriptions/%d?%s", ids[20], query), "")
			require.Equal(t, http.StatusBadRequest, rec.Code, query)
			require.Empty(t, driver.queries)
		}
	})
}
