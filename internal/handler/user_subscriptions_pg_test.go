// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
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
	queries []string
	failAt  int
}

func (d *subscriptionReadDriver) Query(ctx context.Context, query string, args, v any) error {
	d.queries = append(d.queries, query)
	if len(d.queries) == d.failAt {
		return context.Canceled
	}
	return d.Driver.Query(ctx, query, args, v)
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
	page := func(token, query string, total int64, n, budget int) []userapi.UserSubscription {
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
		}
		return out.Items
	}
	for _, item := range page(mine, "?page_size=20", 21, 20, 3) {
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

	rows := page(mine, "", 21, 20, 4)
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
	last := page(mine, "?page=2", 21, 1, 3)[0]
	require.Equal(t, ids[0], last.Subscription.Id)
	require.Empty(t, last.Cycles)
	require.Nil(t, last.Grant)
	page(mine, "?page=3", 21, 0, 2)
	row := page(other, "", 1, 1, 4)[0]
	require.Equal(t, foreign, row.Subscription.Id)
	require.NotNil(t, row.Grant)
	require.Equal(t, theirs, row.Grant.TempBalanceId)
}
