// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 订阅业务层的门禁用例（任务 spec `subscription-service` §8 S1–S15）。
//
// 文件分两段：
//
//	① fake 面（无需 PG）：条款校验、槽号/边界推导、状态派生跳过 purchase-pending、
//	   feature/套餐/活跃订阅三道门禁、自动续费开关的越权与终态判据。
//	② PG 面（需 PG 测试 DSN，见 `internal/testsupport/pgtest`）：真仓储上的
//	   开通 / 发放 / 收口 / 改本期 /
//	   改条款 / 吊销 / 升级 / 下单 / 履约 / 并发缝。
//
// 为什么第二段必须上真库：本切片的持久面是 raw SQL（0023 手写迁移），
// `ON CONFLICT DO NOTHING`、部分唯一索引、`FOR UPDATE` 收口谓词、条件扣款
// 在 fake 上都无法被观测——fake 只钉 **service 的分支与顺序**。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// ---------- ① fake 面 ----------

// subTestProvider 是支付协议的测试替身（checkout 只需要「存在一条可售渠道 +
// 能签出一个 URL」；签名算法不是本切片的被测面）。
type subTestProvider struct{ name domain.ProviderName }

var _ domain.PaymentProvider = subTestProvider{}

func (p subTestProvider) Name() domain.ProviderName { return p.name }
func (subTestProvider) Capabilities() []string      { return []string{"alipay"} }

func (subTestProvider) ConfigSchema() domain.ConfigSchema {
	return domain.ConfigSchema{Fields: []domain.ConfigField{{Name: "token", Secret: true, Required: true}}}
}

func (p subTestProvider) ParseConfig([]byte) (domain.AccountConfig, error) {
	return subTestConfig{provider: p.name, merchant: "merchant-sub"}, nil
}

func (subTestProvider) BuildPayURL(_ domain.AccountConfig, in domain.PayRequest) (string, error) {
	return "https://pay.example.com/" + in.OutTradeNo, nil
}

func (subTestProvider) VerifyNotify(domain.AccountConfig, url.Values) (domain.NotifyEvent, error) {
	return domain.NotifyEvent{}, domain.ErrConfigMissing
}

// subTestConfig 账户凭据替身（`AccountConfigSeal` 是密封接口的唯一合法入口）。
type subTestConfig struct {
	domain.AccountConfigSeal
	provider domain.ProviderName
	merchant string
}

func (c subTestConfig) Provider() domain.ProviderName { return c.provider }
func (c subTestConfig) MerchantRef() string           { return c.merchant }

// newSubService 装配「真实 service.New + fakeStore + 一条可售支付渠道」。
// 订阅总开关与支付开关都打开（否则 checkout 在门禁处就 503）。
func newSubService(t *testing.T) (*Service, *fakeStore) {
	t.Helper()
	return newSubServiceWith(t, subTestProvider{name: "subpay"})
}

func newSubServiceWith(t *testing.T, provider domain.PaymentProvider) (*Service, *fakeStore) {
	t.Helper()
	ctx := context.Background()
	fs := newFakeStore()
	_, err := fs.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	_, err = fs.SetSetting(ctx, domain.SettingPaymentEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	_, err = fs.SetSetting(ctx, domain.SettingNotifyBaseURL, domain.SettingTypeString, "https://api.example.com")
	require.NoError(t, err)
	_, err = fs.SetSetting(ctx, domain.SettingOrderTTLMinutes, domain.SettingTypeNumber, "30")
	require.NoError(t, err)
	store := &paymentAccountStore{
		fakeStore: fs,
		accounts: []*domain.PaymentAccount{{
			ID: 1, Key: "subpay_main", Provider: "subpay", MerchantRef: "merchant-sub",
			DisplayName: "sub", Enabled: true, Priority: 0,
			Config: json.RawMessage(`{"token":"tok"}`), ConfigRevision: 1,
		}},
		channels: map[int64][]*domain.PaymentChannel{
			1: {{AccountID: 1, PayType: "alipay", Enabled: true, Currency: "CNY",
				RateMicro: 7_200_000, MinUSD: 0, MaxUSD: 100_000}},
		},
	}
	snap := settingssnap.New(store, nil)
	require.NoError(t, snap.Load(ctx))
	reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{provider})
	require.NoError(t, err)
	svc := New(Deps{
		Store: store, Invalidate: NopInvalidator{}, EmailCodeStore: fs,
		SettingsSnapshot: snap, PaymentRegistry: reg,
	})
	return svc, fs
}

// TestValidateSubscriptionTerms 三个写面共用的条款校验（spec §1 价格上限）。
func TestValidateSubscriptionTerms(t *testing.T) {
	cases := []struct {
		name  string
		kind  string
		count int
		price int64
		allow int64
		floor int
		grace int
		ok    bool
	}{
		{"合法月周期", domain.PeriodKindMonths, 1, 100, 10, 0, 3, true},
		{"合法日周期", domain.PeriodKindDays, 365, 0, 0, 0, 0, true},
		{"未知 kind", "years", 1, 100, 10, 0, 0, false},
		{"count=0", domain.PeriodKindDays, 0, 100, 10, 0, 0, false},
		{"days 超上限", domain.PeriodKindDays, 366, 100, 10, 0, 0, false},
		{"months 超上限", domain.PeriodKindMonths, 37, 100, 10, 0, 0, false},
		{"价格超 1e16", domain.PeriodKindDays, 1, subscriptionAmountMax + 1, 0, 0, 0, false},
		{"授信超 1e16", domain.PeriodKindDays, 1, 0, subscriptionAmountMax + 1, 0, 0, false},
		{"负价格", domain.PeriodKindDays, 1, -1, 0, 0, 0, false},
		{"负并发", domain.PeriodKindDays, 1, 1, 0, -1, 0, false},
		{"宽限超 30", domain.PeriodKindDays, 1, 1, 0, 0, 31, false},
		{"价格恰在上界", domain.PeriodKindDays, 1, subscriptionAmountMax, subscriptionAmountMax, 0, 30, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateSubscriptionTerms(c.kind, c.count, c.price, c.allow, c.floor, c.grace)
			if c.ok {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidInput)
		})
	}
}

// TestSubscriptionSlotAndBoundary 槽号与边界的推导（spec §4.3：**不**从 started_at
// 迭代；`subscriptions.period_start/period_end` 恒为 `B_m/B_{m+1}`）。
func TestSubscriptionSlotAndBoundary(t *testing.T) {
	svc := &Service{subLoc: time.UTC}
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	sub := &domain.Subscription{
		PlanID: 1, PeriodKind: domain.PeriodKindMonths, PeriodCount: 1, AnchorDay: 1,
		StartedAt: started, PeriodStart: started, PeriodEnd: started.AddDate(0, 1, 0),
	}
	t.Run("n == m ⇒ (period_start, period_end)", func(t *testing.T) {
		start, end, err := svc.cycleBoundary(sub, 0, 0)
		require.NoError(t, err)
		require.Equal(t, sub.PeriodStart, start)
		require.Equal(t, sub.PeriodEnd, end)
	})

	t.Run("n == m+1 ⇒ (period_end, nextBoundary)", func(t *testing.T) {
		start, end, err := svc.cycleBoundary(sub, 0, 1)
		require.NoError(t, err)
		require.Equal(t, sub.PeriodEnd, start)
		require.Equal(t, sub.PeriodEnd.AddDate(0, 1, 0), end,
			"下一边界按当前条款从 period_end 推进（锚点不漂、不迭代 started_at）")
	})

	t.Run("其它槽号是接线错误", func(t *testing.T) {
		_, _, err := svc.cycleBoundary(sub, 0, 5)
		require.ErrorIs(t, err, domain.ErrInternal)
	})

	t.Run("nextBoundary 用当前条款（升级后网格原点重设）", func(t *testing.T) {
		upgraded := *sub
		upgraded.PeriodCount = 2 // 换成两个月
		next, err := svc.nextBoundary(&upgraded)
		require.NoError(t, err)
		require.Equal(t, sub.PeriodEnd.AddDate(0, 2, 0), next,
			"换条款后只影响 B_{n+1} 之后的边界")
	})
}

// TestRecomputeStatusSkipsPurchasePending S13：purchase-pending 不被派生改 active。
func TestRecomputeStatusSkipsPurchasePending(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	// 待支付（订单驱动）：锚点已在过去，派生式会算成 active——必须跳过。
	pending := fs.seedSubscription(domain.Subscription{
		UserID: 1, PlanID: 1, PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
		Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.Add(-time.Hour), PeriodStart: now.Add(-time.Hour), PeriodEnd: now.AddDate(0, 0, 30),
		AnchorDay: 15,
	})
	err := fs.WithTx(ctx, func(tx repository.TxStore) error {
		st, err := svc.recomputeStatusTx(ctx, tx, pending, now)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusPending, st,
			"purchase-pending 是「待支付」，不由 started_at 派生")
		return nil
	})
	require.NoError(t, err)

	// 管理员排期（时间驱动）：锚点在将来 ⇒ pending 也是派生的，但这一类**会**被重算。
	scheduled := fs.seedSubscription(domain.Subscription{
		UserID: 2, PlanID: 1, PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: now.Add(24 * time.Hour), PeriodStart: now.Add(24 * time.Hour),
		PeriodEnd: now.AddDate(0, 0, 31), AnchorDay: 16,
	})
	err = fs.WithTx(ctx, func(tx repository.TxStore) error {
		st, err := svc.recomputeStatusTx(ctx, tx, scheduled, now)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusPending, st)
		require.Equal(t, domain.SubscriptionStatusPending, scheduled.Status)
		return nil
	})
	require.NoError(t, err)
	got, err := fs.GetSubscription(ctx, scheduled.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusPending, got.Status, "派生值已落库")
}

// TestSubscriptionEnabledReadFace `SubscriptionEnabled()` 读快照（缺省 false）。
func TestSubscriptionEnabledReadFace(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	snap := settingssnap.New(fs, nil)
	require.NoError(t, snap.Load(ctx))
	svc := &Service{store: fs, settings: snap}
	require.False(t, svc.SubscriptionEnabled(), "缺省关闭 = 现状行为不变")

	_, err := fs.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	require.NoError(t, snap.Load(ctx))
	require.True(t, svc.SubscriptionEnabled())
}

func TestSubscriptionFakePages(t *testing.T) {
	fs := newFakeStore()
	for id := int64(1); id <= 201; id++ {
		fs.seedSubscription(domain.Subscription{ID: id})
	}
	first, total, err := fs.ListSubscriptions(t.Context(), inputmodel.SubscriptionListQuery{Limit: 200})
	require.NoError(t, err)
	require.EqualValues(t, 201, total)
	require.Len(t, first, 200)
	require.EqualValues(t, 2, first[199].ID)
	last, total, err := fs.ListSubscriptions(t.Context(), inputmodel.SubscriptionListQuery{Limit: 200, Offset: 200})
	require.NoError(t, err)
	require.EqualValues(t, 201, total)
	require.Len(t, last, 1)
	require.EqualValues(t, 1, last[0].ID)
}

// TestUserPlanAndSubscriptionListGates 用户面读受总开关约束（spec §1 降级面）。
func TestUserPlanAndSubscriptionListGates(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}}

	_, _, err := svc.ListAvailableSubscriptionPlans(ctx, 0, 0)
	require.ErrorIs(t, err, ErrFeatureDisabled, "feature 关 ⇒ 503 语义")
	require.ErrorIs(t, err, ErrUnavailable)

	_, _, err = svc.ListUserSubscriptions(ctx, 1, 20, 0)
	require.ErrorIs(t, err, ErrFeatureDisabled)
	_, _, err = svc.ListUserSubscriptions(ctx, 0, 20, 0)
	require.ErrorIs(t, err, ErrInvalidInput, "缺身份先于开关判定")

	// 管理员面不受总开关限制（运营保留能力）。
	_, _, err = svc.ListSubscriptionPlans(ctx, inputmodel.PlanListQuery{})
	require.NoError(t, err)

	// 可售过滤：停用/软删的套餐不出现在用户面。
	fs.seedPlan(domain.SubscriptionPlan{Name: "off", PeriodKind: domain.PeriodKindDays,
		PeriodCount: 30, Price: 100, Enabled: false})
	fs.seedPlan(domain.SubscriptionPlan{Name: "on", PeriodKind: domain.PeriodKindDays,
		PeriodCount: 30, Price: 100, Enabled: true})
	// 打开总开关（读面在 service 层收口，因此这里必须走真实快照）。
	_, err = fs.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	snap := settingssnap.New(fs, nil)
	require.NoError(t, snap.Load(ctx))
	svc.settings = snap
	plans, total, err := svc.ListAvailableSubscriptionPlans(ctx, 0, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, plans, 1)
	require.Equal(t, "on", plans[0].Name)
}

// TestCheckoutGuards checkout 的三道门禁 + 陈旧 pending 清理（spec §1.1 / §9 S9）。
func TestCheckoutGuards(t *testing.T) {
	ctx := context.Background()
	svc, fs := newSubService(t)
	now := time.Now().UTC()

	disabled := fs.seedPlan(domain.SubscriptionPlan{Name: "sub-off", PeriodKind: domain.PeriodKindDays,
		PeriodCount: 30, Price: 100_000_000, Allowance: 50_000_000, Enabled: false})
	live := fs.seedPlan(domain.SubscriptionPlan{Name: "sub-live", PeriodKind: domain.PeriodKindDays,
		PeriodCount: 30, Price: 100_000_000, Allowance: 50_000_000, Enabled: true})
	u := seedUser(t, fs, "sub-checkout@example.com", 0, 0)

	t.Run("套餐不可用 ⇒ 404", func(t *testing.T) {
		_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: disabled.ID, PayType: "alipay",
		})
		require.ErrorIs(t, err, ErrPlanUnavailable)
		require.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("未知套餐 ⇒ 404", func(t *testing.T) {
		_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: 999_999, PayType: "alipay",
		})
		require.ErrorIs(t, err, ErrPlanUnavailable)
	})

	t.Run("正常下单：pending 订阅行 + 订单同事务", func(t *testing.T) {
		res, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: live.ID, PayType: "alipay",
		})
		require.NoError(t, err)
		require.NotZero(t, res.SubscriptionID)
		require.Contains(t, res.PayURL, "https://pay.example.com/")
		require.Equal(t, domain.OrderKindSubscription, res.Order.Kind)
		require.Equal(t, domain.OrderStatusPending, res.Order.Status)
		require.Equal(t, live.Price, res.Order.CreditMilli, "pending 单锁价 = plan.price")
		require.NotNil(t, res.Order.SubscriptionID)
		require.Equal(t, res.SubscriptionID, *res.Order.SubscriptionID)
		require.NotZero(t, res.Order.ExpiresAt.After(res.Order.CreatedAt), "expires_at = created_at + ttl")

		sub, err := fs.GetSubscription(ctx, res.SubscriptionID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusPending, sub.Status)
		require.Equal(t, domain.SubscriptionSourcePurchase, sub.Source)
		require.False(t, sub.AutoRenew)
		require.Equal(t, now.Truncate(24*time.Hour).Day(), sub.AnchorDay, "anchor_day = day(now in subLoc=UTC)")
	})

	t.Run("有活跃订阅（未决订单有效）⇒ 409", func(t *testing.T) {
		_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: live.ID, PayType: "alipay",
		})
		require.ErrorIs(t, err, ErrSubscriptionExists)
		require.ErrorIs(t, err, ErrConflict)
	})

	t.Run("陈旧 pending 被清理后可以重新下单", func(t *testing.T) {
		active, err := fs.GetActiveSubscriptionByUser(ctx, u.ID)
		require.NoError(t, err)
		require.NotNil(t, active)
		// 把未决订单的 expires_at 拨到过去 = 弃单（spec §1.1 的 `orders.expires_at <= now()`）。
		fs.mu.Lock()
		for _, o := range fs.orders {
			if o.SubscriptionID != nil && *o.SubscriptionID == active.ID {
				o.ExpiresAt = now.Add(-time.Minute)
			}
		}
		fs.mu.Unlock()

		res, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: live.ID, PayType: "alipay",
		})
		require.NoError(t, err, "陈旧 pending 行被置 canceled 后不再占用一人一活跃名额")

		old, err := fs.GetSubscription(ctx, active.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, old.Status)
		require.NotNil(t, old.CanceledAt, "canceled_at 必须写（否则下次 recomputeStatus 按 NULL 派生）")

		events, err := fs.ListEvents(ctx, active.ID, 0)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, domain.SubscriptionEventCheckoutAbandoned, events[0].Action)

		require.NotEqual(t, active.ID, res.SubscriptionID, "新单是另一条 pending 行")
	})

	t.Run("price <= 0 ⇒ 400", func(t *testing.T) {
		free := fs.seedPlan(domain.SubscriptionPlan{Name: "sub-free", PeriodKind: domain.PeriodKindDays,
			PeriodCount: 30, Price: 0, Enabled: true})
		other := seedUser(t, fs, "sub-free@example.com", 0, 0)
		_, err := svc.CheckoutSubscription(ctx, other.ID, SubscriptionCheckoutInput{
			PlanID: free.ID, PayType: "alipay",
		})
		require.ErrorIs(t, err, ErrInvalidInput)
	})

	t.Run("有活跃订阅 + 套餐不可用 ⇒ 409（先于 404）", func(t *testing.T) {
		// spec §1 的顺序：清理 → recomputeStatus → 409 → 404。两者同时成立时必须提示
		// 「去改单/续订」，而不是把用户打发去换套餐。
		_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: disabled.ID, PayType: "alipay",
		})
		require.ErrorIs(t, err, ErrSubscriptionExists)
		require.NotErrorIs(t, err, ErrPlanUnavailable)
	})

	t.Run("未知 pay_type ⇒ 400", func(t *testing.T) {
		other := seedUser(t, fs, "sub-paytype@example.com", 0, 0)
		_, err := svc.CheckoutSubscription(ctx, other.ID, SubscriptionCheckoutInput{
			PlanID: live.ID, PayType: "bitcoin",
		})
		require.ErrorIs(t, err, ErrInvalidInput)
	})
}

// TestSetAutoRenewGuards 自动续费开关：只能改自己的、非终态（spec §1 / S11）。
func TestSetAutoRenewGuards(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}}
	now := time.Now().UTC()

	sub := fs.seedSubscription(domain.Subscription{
		UserID: 7, PlanID: 1, PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.Add(-24 * time.Hour), PeriodStart: now.Add(-24 * time.Hour),
		PeriodEnd: now.AddDate(0, 0, 29), AnchorDay: now.Day(),
	})

	t.Run("别人的订阅 ⇒ 404（不暴露存在性）", func(t *testing.T) {
		_, err := svc.SetSubscriptionAutoRenew(ctx, 8, sub.ID, true)
		require.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("自己的活跃订阅可开关 + 事件", func(t *testing.T) {
		got, err := svc.SetSubscriptionAutoRenew(ctx, 7, sub.ID, true)
		require.NoError(t, err)
		require.True(t, got.AutoRenew)
		events, err := fs.ListEvents(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, domain.SubscriptionEventAutoRenewOn, events[0].Action)
		require.Equal(t, domain.SubscriptionActorUser, events[0].ActorKind)

		_, err = svc.SetSubscriptionAutoRenew(ctx, 7, sub.ID, false)
		require.NoError(t, err)
		events, err = fs.ListEvents(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionEventAutoRenewOff, events[0].Action)
	})

	t.Run("终态不可改 ⇒ 409", func(t *testing.T) {
		dead := fs.seedSubscription(domain.Subscription{
			UserID: 9, PlanID: 1, PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
			Status: domain.SubscriptionStatusCanceled, Source: domain.SubscriptionSourceAdmin,
			StartedAt: now.Add(-48 * time.Hour), PeriodStart: now.Add(-48 * time.Hour),
			PeriodEnd: now.Add(-24 * time.Hour), AnchorDay: now.Day(),
		})
		canceledAt := now.Add(-time.Hour)
		dead.CanceledAt = &canceledAt
		fs.mu.Lock()
		fs.subs[dead.ID] = dead
		fs.mu.Unlock()
		_, err := svc.SetSubscriptionAutoRenew(ctx, 9, dead.ID, true)
		require.ErrorIs(t, err, ErrSubscriptionInactive)
		require.ErrorIs(t, err, ErrConflict)
	})
}

// ---------- ② PG 面 ----------

// pgSubRepos 造一个真仓储（每个用例一个私有克隆库）。
func pgSubRepos(t *testing.T) *repository.Repository {
	t.Helper()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(context.Background(),
		entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)
	return repos
}

// pgSubSvc 造「真仓储 + 最小 Service」（不发失效、不装配支付）。
func pgSubSvc(t *testing.T) (*Service, *repository.Repository) {
	t.Helper()
	repos := pgSubRepos(t)
	return &Service{store: repos, inv: &invRecorder{}}, repos
}

// subPGStore 在真仓储上覆盖支付读面（checkout 只需要「有一条可售渠道」）。
type subPGStore struct {
	*repository.Repository
	pay *paymentAccountStore
}

func (s *subPGStore) ListPaymentAccounts(ctx context.Context) ([]*domain.PaymentAccount, error) {
	return s.pay.ListPaymentAccounts(ctx)
}

func (s *subPGStore) ListAllPaymentChannels(ctx context.Context) ([]*domain.PaymentChannel, error) {
	return s.pay.ListAllPaymentChannels(ctx)
}

// subFailPayURLProvider 是 `BuildPayURL` 恒错的支付协议替身（S9 的 payURL 失败面：
// 建单成功、签名失败 ⇒ 关单 + pending 行 canceled + `checkout_payurl_failed`）。
type subFailPayURLProvider struct{ subTestProvider }

func (subFailPayURLProvider) BuildPayURL(domain.AccountConfig, domain.PayRequest) (string, error) {
	return "", errors.New("pay url signing failed")
}

// pgSubCheckoutSvc 装配 checkout/履约需要的依赖：设置快照（订阅+支付开、回调基址）
// + 支付协议替身 + 一条可售渠道。
func pgSubCheckoutSvc(t *testing.T) (*Service, *repository.Repository) {
	t.Helper()
	svc, repos, _ := pgSubCheckoutSvcWith(t, subTestProvider{name: "subpay"})
	return svc, repos
}

// pgSubCheckoutSvcWith 同 `pgSubCheckoutSvc`，但可替换支付协议替身，并返回发布记录器
// （`checkout` 的补偿路径只有一条 publish，用它钉住"不重复发布"）。
func pgSubCheckoutSvcWith(t *testing.T, provider domain.PaymentProvider) (*Service, *repository.Repository, *pubRecorder) {
	t.Helper()
	repos := pgSubRepos(t)
	ctx := context.Background()
	_, err := repos.SetSetting(ctx, domain.SettingSubscriptionEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	_, err = repos.SetSetting(ctx, domain.SettingPaymentEnabled, domain.SettingTypeSwitch, "true")
	require.NoError(t, err)
	_, err = repos.SetSetting(ctx, domain.SettingNotifyBaseURL, domain.SettingTypeString, "https://api.example.com")
	require.NoError(t, err)
	_, err = repos.SetSetting(ctx, domain.SettingOrderTTLMinutes, domain.SettingTypeNumber, "30")
	require.NoError(t, err)

	pay := &paymentAccountStore{
		fakeStore: newFakeStore(),
		accounts: []*domain.PaymentAccount{{
			ID: 1, Key: "subpay_main", Provider: "subpay", MerchantRef: "merchant-sub",
			DisplayName: "sub", Enabled: true, Priority: 0,
			Config: json.RawMessage(`{"token":"tok"}`), ConfigRevision: 1,
		}},
		channels: map[int64][]*domain.PaymentChannel{
			1: {{AccountID: 1, PayType: "alipay", Enabled: true, Currency: "CNY",
				RateMicro: 7_200_000, MinUSD: 0, MaxUSD: 100_000}},
		},
	}
	store := &subPGStore{Repository: repos, pay: pay}
	snap := settingssnap.New(store, nil)
	require.NoError(t, snap.Load(ctx))
	reg, err := domain.NewProviderRegistry([]domain.PaymentProvider{provider})
	require.NoError(t, err)
	pr := &pubRecorder{}
	svc := New(Deps{
		Store: store, Invalidate: NopInvalidator{}, EmailCodeStore: newFakeStore(),
		SettingsSnapshot: snap, PaymentRegistry: reg, Publisher: pr,
	})
	return svc, repos, pr
}

// pgSubExec 在**另一条连接**上执行一条语句（A3 的 FEFO 交错用例需要并发会话）。
func pgSubExec(ctx context.Context, t *testing.T, query string, args ...any) error {
	t.Helper()
	conn, err := pgx.Connect(ctx, pgtest.Clone(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	_, err = conn.Exec(ctx, query, args...)
	return err
}

// pgSubUserRow 建一个可挂订阅的用户。
func pgSubUserRow(t *testing.T, repos *repository.Repository, email string, balance int64) *domain.User {
	t.Helper()
	ctx := context.Background()
	u, err := repos.CreateUser(ctx, &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	if balance != 0 {
		require.NoError(t, repos.UpdateUserBalance(ctx, u.ID, balance))
	}
	return u
}

// pgSubPlanRow 建一个套餐。
func pgSubPlanRow(t *testing.T, repos *repository.Repository, name string, kind string, count int,
	price, allowance int64) *domain.SubscriptionPlan {
	t.Helper()
	p, err := repos.CreatePlan(context.Background(), &domain.SubscriptionPlan{
		Name: name, PeriodKind: kind, PeriodCount: count, Price: price, Allowance: allowance,
		Enabled: true, GraceDays: 2,
	})
	require.NoError(t, err)
	return p
}

// pgSubSeed 直接在库里种一条订阅行（绕过 service 的时间推导——测试需要「当前周期
// 已经过去」这类无法用真实时钟造出来的状态）。
func pgSubSeed(t *testing.T, repos *repository.Repository, sub *domain.Subscription) *domain.Subscription {
	t.Helper()
	created, err := repos.CreateSubscription(context.Background(), sub)
	require.NoError(t, err)
	return created
}

// pgSubSeedCycle 种一条周期行并回填授信行（`issue` 的三句写法的等价物）。
func pgSubSeedCycle(t *testing.T, repos *repository.Repository, cycle *domain.SubscriptionCycle, grantAmount int64) (*domain.SubscriptionCycle, *int64) {
	t.Helper()
	ctx := context.Background()
	id, inserted, err := repos.InsertCycle(ctx, cycle)
	require.NoError(t, err)
	require.True(t, inserted)
	var tempID *int64
	if grantAmount > 0 {
		note := fmt.Sprintf("sub:%d:%d", cycle.SubscriptionID, cycle.CycleIndex)
		tid, err := repos.CreateTempBalanceReturningID(ctx, 1, grantAmount, &cycle.PeriodEnd, &note)
		require.NoError(t, err)
		require.NoError(t, repos.SetCycleGrant(ctx, id, tid))
		tempID = &tid
	}
	out, err := repos.GetCycle(ctx, cycle.SubscriptionID, cycle.CycleIndex, cycle.Segment)
	require.NoError(t, err)
	return out, tempID
}

// TestAdminCreateSubscription_PG S2：后台开通的两条路径（将来 pending / 立即 issue）
// + anchor_day + 免单无订单 + 事件。
func TestAdminCreateSubscription_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-admin-plan", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-admin-sub@example.com", 0)
	// PG 的 timestamptz 是微秒精度：夹具一律截到微秒，否则往返比较会差纳秒。
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("将来 ⇒ 只建行（pending），不发放", func(t *testing.T) {
		starts := now.Add(72 * time.Hour)
		sub, err := svc.CreateSubscription(ctx, AdminSubscriptionInput{
			UserID: u.ID, PlanID: plan.ID, StartsAt: starts,
		})
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusPending, sub.Status)
		require.Equal(t, domain.SubscriptionSourceAdmin, sub.Source)
		require.Equal(t, starts.UTC(), sub.StartedAt.UTC())
		require.Equal(t, starts.UTC(), sub.PeriodStart.UTC(), "period_start = B_0 = started_at")
		require.Equal(t, starts.AddDate(0, 0, 30).UTC(), sub.PeriodEnd.UTC(), "period_end = B_1")
		require.Equal(t, starts.Day(), sub.AnchorDay, "anchor_day = day(started_at in subLoc)")

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Empty(t, cycles, "排期未开始不发放")

		events, err := repos.ListEvents(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, domain.SubscriptionEventAdminGrantNoOrder, events[0].Action)
		require.Equal(t, domain.SubscriptionActorAdmin, events[0].ActorKind)
	})

	t.Run("过去 ⇒ 立即 issue(n=0)，免单无订单", func(t *testing.T) {
		// 容差窗内（2 × sweep_interval = 120s）⇒ 首期按整周期发放（设计 §7.2 F2 第 1 条）。
		starts := now.Add(-10 * time.Second)
		// 另一个用户：`subscriptions_one_active_user` 是「一人一活跃」，上一条 pending
		// 行仍占着同一用户的名额（这正是那条索引要表达的语义）。
		other := pgSubUserRow(t, repos, "pg-admin-sub-past@example.com", 0)
		sub, err := svc.CreateSubscription(ctx, AdminSubscriptionInput{
			UserID: other.ID, PlanID: plan.ID, StartsAt: starts,
		})
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusActive, sub.Status)

		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, cycles, 1)
		c := cycles[0]
		require.Equal(t, 0, c.CycleIndex)
		require.Equal(t, 0, c.Segment)
		require.Nil(t, c.OrderID, "管理员补发没有付款单")
		require.Zero(t, c.ChargedAmount, "免单")
		require.Equal(t, 10000, c.ProrationBP, "容差内 ⇒ 整周期（2×sweep_interval）")
		require.Equal(t, int64(1_000), c.GrantedAmount)
		require.Nil(t, c.ChangeKind, "整周期首期不写 change_kind")
		require.NotNil(t, c.GrantTempBalanceID, "授信行必须回填")

		grant, err := repos.GetTempBalance(ctx, *c.GrantTempBalanceID)
		require.NoError(t, err)
		require.Equal(t, int64(1_000), grant.Amount)
		require.Equal(t, sub.PeriodEnd.UTC(), grant.ExpiresAt.UTC(), "授信 expires_at = period_end（作废由到期自然发生）")
		require.Contains(t, *grant.Note, fmt.Sprintf("sub:%d:0", sub.ID))

		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusActive, after.Status)
	})

	t.Run("首期已整期过去 ⇒ cycle_skipped，不建行", func(t *testing.T) {
		other := pgSubUserRow(t, repos, "pg-admin-skip@example.com", 0)
		starts := now.AddDate(0, 0, -100)
		sub, err := svc.CreateSubscription(ctx, AdminSubscriptionInput{
			UserID: other.ID, PlanID: plan.ID, StartsAt: starts,
		})
		require.NoError(t, err)
		cycles, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Empty(t, cycles, "整周期已过 ⇒ 不补发（绝不签发已过期授信）")
		events, err := repos.ListEvents(ctx, sub.ID, 0)
		require.NoError(t, err)
		var skipped bool
		for _, e := range events {
			if e.Action == domain.SubscriptionEventCycleSkipped {
				skipped = true
			}
		}
		require.True(t, skipped, "跳过必须留证据（管理员据此判断补开还是退款）")
		require.Equal(t, domain.SubscriptionStatusExpired, sub.Status)
	})

	t.Run("软删套餐 ⇒ 404", func(t *testing.T) {
		gone := pgSubPlanRow(t, repos, "pg-admin-gone", domain.PeriodKindDays, 30, 100, 0)
		require.NoError(t, repos.SoftDeletePlan(ctx, gone.ID))
		other := pgSubUserRow(t, repos, "pg-admin-gone-user@example.com", 0)
		_, err := svc.CreateSubscription(ctx, AdminSubscriptionInput{
			UserID: other.ID, PlanID: gone.ID,
		})
		require.ErrorIs(t, err, ErrPlanUnavailable)
	})
}

// TestIssueIdempotent_PG S3/S15：同槽同段只发一次；**8 并发**只有一个 issued。
func TestIssueIdempotent_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-issue-plan", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-issue@example.com", 0)
	now := time.Now().UTC().Truncate(time.Microsecond)

	sub, err := svc.CreateSubscription(ctx, AdminSubscriptionInput{
		UserID: u.ID, PlanID: plan.ID, StartsAt: now.Add(-time.Minute),
	})
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusActive, sub.Status)

	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1, "开通时已发首期")

	t.Run("重复 issue 同槽返回 already（不报错、不建第二行）", func(t *testing.T) {
		outcome := IssueOutcomeIssued
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			locked, err := tx.GetSubscriptionForUpdate(ctx, sub.ID)
			require.NoError(t, err)
			var issueErr error
			outcome, issueErr = svc.issueTx(ctx, tx, locked, 0, 0, nil, 0,
				domain.SubscriptionActorWorker, 0, now)
			return issueErr
		}))
		require.Equal(t, IssueOutcomeAlready, outcome)
		again, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, again, 1, "subscription_cycles_slot_key 是闸门")
	})

	t.Run("8 并发同槽发放只成功一次", func(t *testing.T) {
		other := pgSubUserRow(t, repos, "pg-issue-race@example.com", 0)
		raceSub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: other.ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
			StartedAt: now.Add(-time.Minute), PeriodStart: now.Add(-time.Minute),
			PeriodEnd: now.AddDate(0, 0, 30), AnchorDay: now.Day(),
		})

		const workers = 8
		start := make(chan struct{})
		outcomes := make([]IssueOutcome, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = repos.WithTx(ctx, func(tx repository.TxStore) error {
					locked, err := tx.GetSubscriptionForUpdate(ctx, raceSub.ID)
					if err != nil {
						return err
					}
					outcomes[i], err = svc.issueTx(ctx, tx, locked, 0, 0, nil, 0,
						domain.SubscriptionActorWorker, 0, now)
					return err
				})
			}(i)
		}
		close(start)
		wg.Wait()

		issued := 0
		for i, err := range errs {
			require.NoError(t, err, "worker %d", i)
			if outcomes[i] == IssueOutcomeIssued {
				issued++
			}
		}
		require.Equal(t, 1, issued, "同一槽只允许一次真实发放")
		rows, err := repos.ListCycles(ctx, raceSub.ID)
		require.NoError(t, err)
		require.Len(t, rows, 1)
	})
}

func TestSubscriptionLatestCycleIndex_PG(t *testing.T) {
	ctx := t.Context()
	svc, r := pgSubSvc(t)
	p := pgSubPlanRow(t, r, "slots", domain.PeriodKindDays, 30, 150, 2000)
	u := pgSubUserRow(t, r, "slots@example.com", 0)
	now := svc.subscriptionNow().Truncate(time.Microsecond)
	sub := pgSubSeed(t, r, &domain.Subscription{
		UserID: u.ID, PlanID: p.ID, PeriodKind: p.PeriodKind, PeriodCount: p.PeriodCount,
		Price: p.Price, Allowance: p.Allowance, Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: now, PeriodStart: now, PeriodEnd: now.AddDate(0, 0, 30), AnchorDay: now.Day(),
	})
	require.NoError(t, r.WithTx(ctx, func(tx repository.TxStore) error {
		locked, err := tx.GetSubscriptionForUpdate(ctx, sub.ID)
		require.NoError(t, err)
		check := func(current, next int) {
			t.Helper()
			got, err := tx.NextCycleIndex(ctx, sub.ID)
			require.NoError(t, err)
			require.Equal(t, next, got)
			require.Equal(t, current, max(got-1, 0))
			for _, n := range []int{current - 1, current + 2} {
				_, err := svc.issueTx(ctx, tx, locked, n, 0, nil, 0, domain.SubscriptionActorAdmin, 0, now)
				require.ErrorIs(t, err, domain.ErrInternal)
			}
		}
		check(0, 0)
		for _, slot := range [][2]int{{0, 0}, {3, 1}, {3, 2}} {
			end := sub.PeriodEnd
			if slot[1] == 2 {
				end = end.AddDate(0, 0, 1) // 重放必须匹配期末，不能直接返回最后一段。
			}
			id, inserted, err := tx.InsertCycle(ctx, &domain.SubscriptionCycle{
				SubscriptionID: sub.ID, CycleIndex: slot[0], Segment: slot[1], PlanID: p.ID,
				PeriodKind: p.PeriodKind, PeriodCount: p.PeriodCount, PeriodStart: now, PeriodEnd: end,
			})
			require.NoError(t, err)
			require.True(t, inserted)
			_, err = tx.SetCycleSettled(ctx, id, domain.SubscriptionCloseReasonExpire, 0)
			require.NoError(t, err)
			if slot[0] == 3 {
				check(3, 4)
			}
		}
		return nil
	}))
	cycles, err := r.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 3)
	credits, err := r.ListTempBalances(ctx, inputmodel.ListQuery{Sort: "expires_at"}, u.ID)
	require.NoError(t, err)
	require.Zero(t, credits.Total)
	require.Empty(t, pgSubEventActions(t, r, sub.ID))
	out, replay, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Equal(t, IssueOutcomeAlready, out)
	require.NotNil(t, replay)
	require.Equal(t, 3, replay.CycleIndex)
	require.Equal(t, 1, replay.Segment)
}

// TestGrantSubscriptionCycle_PG 补发：收口上一期 → 在 meta 槽发放；幂等。
func TestGrantSubscriptionCycle_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-grant-plan", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-grant@example.com", 0)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 当前周期已经过去（period_end = now-5d），下一期的边界（period_end+30d）在将来。
	periodStart := now.AddDate(0, 0, -35)
	periodEnd := now.AddDate(0, 0, -5)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(),
	})
	_, tempID := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 700)
	require.NotNil(t, tempID)

	t.Run("到点补发下一期：先收口上一期", func(t *testing.T) {
		outcome, issued, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Equal(t, IssueOutcomeIssued, outcome)
		require.NotNil(t, issued)
		require.Equal(t, 1, issued.CycleIndex)
		require.Equal(t, 0, issued.Segment)
		require.Nil(t, issued.OrderID, "免单补发没有订单")
		require.Zero(t, issued.ChargedAmount)
		require.Greater(t, issued.ProrationBP, 0)
		require.Less(t, issued.ProrationBP, 10000, "迟到 ⇒ 折算（不吞已付时长）")
		require.Equal(t, domain.SubscriptionChangeKind(""), derefKind(issued.ChangeKind),
			"非首期不写 initial_partial")

		// 上一期已收口（收口点唯一：下一期发放前）。
		old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, old.SettledAt)
		require.Equal(t, domain.SubscriptionCloseReasonExpire, *old.CloseReason)
		require.Equal(t, int64(700), old.UnusedAmount, "unused 快照来自收口那一刻的授信行")

		// 订阅时间真值推进到 B_1/B_2。
		after, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, periodEnd.UTC(), after.PeriodStart.UTC())
		require.Equal(t, periodEnd.AddDate(0, 0, 30).UTC(), after.PeriodEnd.UTC())
		require.Equal(t, domain.SubscriptionStatusActive, after.Status)
		require.Equal(t, periodStart.UTC(), after.StartedAt.UTC(), "锚点永不改写")
	})

	t.Run("串行重放：返回 already + 上一格周期行（不是 409）", func(t *testing.T) {
		// 上一次调用已经把 `period_end` 推到将来；重放命中「期末 == 当前 period_end 的
		// 周期行」⇒ spec §5 的「已发放返回既存」：返回那一行，而不是"没到点"的 409。
		outcome, existing, err := svc.GrantSubscriptionCycle(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Equal(t, IssueOutcomeAlready, outcome)
		require.NotNil(t, existing, "已发放的重放必须回读既存周期")
		require.Equal(t, 1, existing.CycleIndex, "返回上一次补发的那一格")
		require.Equal(t, 0, existing.Segment)

		rows, err := repos.ListCycles(ctx, sub.ID)
		require.NoError(t, err)
		require.Len(t, rows, 2, "重放不产生第三行周期")
	})

	t.Run("period_end 未到且从未发放 ⇒ 409", func(t *testing.T) {
		fresh := pgSubSeed(t, repos, &domain.Subscription{
			UserID: pgSubUserRow(t, repos, "pg-grant-fresh@example.com", 0).ID, PlanID: plan.ID,
			PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
			StartedAt: now.Add(-time.Hour), PeriodStart: now.Add(-time.Hour),
			PeriodEnd: now.AddDate(0, 0, 29), AnchorDay: now.Day(),
		})
		// 没有任何周期行 ⇒ `cycleAtPeriodEnd` 找不到"已发放"的当期行 ⇒ 真·未到点。
		outcome, existing, err := svc.GrantSubscriptionCycle(ctx, fresh.ID, 0)
		require.ErrorIs(t, err, ErrConflict)
		require.Equal(t, IssueOutcomeSkipped, outcome)
		require.Nil(t, existing)
	})
}

func derefKind(k *domain.SubscriptionChangeKind) domain.SubscriptionChangeKind {
	if k == nil {
		return ""
	}
	return *k
}

// TestPatchSubscriptionCycle_PG S5：改本期额度（不改条款、下一期回套餐值）。
func TestPatchSubscriptionCycle_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-patch-cycle", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-patch-cycle@example.com", 0)
	now := time.Now().UTC().Truncate(time.Microsecond)

	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	_, tempID := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 1_000)
	require.NotNil(t, tempID)

	t.Run("调小：只改本期，不追缴", func(t *testing.T) {
		got, err := svc.PatchSubscriptionCycle(ctx, sub.ID, 0, 400, 0)
		require.NoError(t, err)
		require.Equal(t, int64(400), got.GrantedAmount)
		grant, err := repos.GetTempBalance(ctx, *tempID)
		require.NoError(t, err)
		require.Equal(t, int64(400), grant.Amount, "delta = 400-1000 = -600")

		terms, err := repos.GetSubscription(ctx, sub.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1_000), terms.Allowance, "条款不动（下一期回到套餐值）")

		events, err := repos.ListEvents(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionEventCycleOverride, events[0].Action)
		var detail map[string]any
		require.NoError(t, json.Unmarshal(events[0].Detail, &detail))
		require.EqualValues(t, 1_000, detail["old_granted"])
		require.EqualValues(t, 400, detail["new_granted"])
		require.EqualValues(t, 1_000, detail["old_amount"])
		require.EqualValues(t, 400, detail["new_amount"])
	})

	t.Run("调大：加授信", func(t *testing.T) {
		got, err := svc.PatchSubscriptionCycle(ctx, sub.ID, 0, 2_500, 0)
		require.NoError(t, err)
		require.Equal(t, int64(2_500), got.GrantedAmount)
		grant, err := repos.GetTempBalance(ctx, *tempID)
		require.NoError(t, err)
		require.Equal(t, int64(2_500), grant.Amount)
	})

	t.Run("调成负数 ⇒ 400", func(t *testing.T) {
		_, err := svc.PatchSubscriptionCycle(ctx, sub.ID, 0, -1, 0)
		require.ErrorIs(t, err, ErrInvalidInput)
	})

	t.Run("0 额周期（无授信行）⇒ 409", func(t *testing.T) {
		// 纯权益套餐（allowance=0）的周期行没有授信行 ⇒ 没有可调的对象。
		freePlan := pgSubPlanRow(t, repos, "pg-patch-cycle-free", domain.PeriodKindDays, 30, 0, 0)
		freeUser := pgSubUserRow(t, repos, "pg-patch-cycle-free@example.com", 0)
		freeSub := pgSubSeed(t, repos, &domain.Subscription{
			UserID: freeUser.ID, PlanID: freePlan.ID,
			PeriodKind: freePlan.PeriodKind, PeriodCount: freePlan.PeriodCount,
			Price: freePlan.Price, Allowance: freePlan.Allowance,
			Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
			StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
			PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
		})
		pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
			SubscriptionID: freeSub.ID, CycleIndex: 0, Segment: 0,
			PlanID: freePlan.ID, PeriodKind: freePlan.PeriodKind, PeriodCount: freePlan.PeriodCount,
			Price: freePlan.Price, Allowance: freePlan.Allowance,
			PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
			GrantedAmount: 0, ProrationBP: 10000,
		}, 0)
		_, err := svc.PatchSubscriptionCycle(ctx, freeSub.ID, 0, 10, 0)
		require.ErrorIs(t, err, ErrConflict)
	})

	t.Run("已收口周期 ⇒ 409", func(t *testing.T) {
		require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
			open, err := tx.GetOpenCycleForUpdate(ctx, sub.ID)
			require.NoError(t, err)
			_, err = tx.SetCycleSettled(ctx, open.ID, domain.SubscriptionCloseReasonRevoke, 0)
			return err
		}))
		_, err := svc.PatchSubscriptionCycle(ctx, sub.ID, 0, 10, 0)
		require.ErrorIs(t, err, ErrConflict)
	})
}

// TestPatchSubscriptionTerms_PG S6：改条款只影响后续（不改当前周期/授信）。
func TestPatchSubscriptionTerms_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-patch-terms", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-patch-terms@example.com", 0)
	now := time.Now().UTC().Truncate(time.Microsecond)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourceAdmin,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	cycle, _ := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 1_000)

	got, err := svc.PatchSubscriptionTerms(ctx, sub.ID, SubscriptionTermsInput{
		PeriodKind: domain.PeriodKindMonths, PeriodCount: 3,
		Price: 5_000, Allowance: 7_000, ConcurrencyFloor: 4, GraceDays: 5,
	}, 0)
	require.NoError(t, err)
	require.Equal(t, domain.PeriodKindMonths, got.PeriodKind)
	require.Equal(t, int64(7_000), got.Allowance)
	require.Equal(t, 5, got.GraceDays)
	require.Equal(t, now.AddDate(0, 0, -5).UTC(), got.PeriodStart.UTC(), "不改时间真值")
	require.Equal(t, now.AddDate(0, 0, 25).UTC(), got.PeriodEnd.UTC())

	after, err := repos.GetCycle(ctx, sub.ID, 0, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1_000), after.GrantedAmount, "当前周期行不受影响")
	require.Equal(t, int64(1_000), after.Allowance, "周期行的条款快照不变")

	// 事件是 `terms_override`，**不是** `cycle_override`：前者改后续每期的条款，后者
	// 改当前这一期（报表要能分清两类变更）。
	events, err := repos.ListEvents(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, domain.SubscriptionEventTermsOverride, events[0].Action,
		"改条款必须写 terms_override（不得借 cycle_override 之名）")
	require.Nil(t, events[0].CycleIndex, "条款变更不带槽号")
	var detail map[string]any
	require.NoError(t, json.Unmarshal(events[0].Detail, &detail))
	require.Equal(t, "terms", detail["scope"])
	require.EqualValues(t, 7_000, detail["allowance"])

	// 下一期的边界按**新条款**推进（网格原点重设只作用于下一周期）。
	require.NoError(t, repos.WithTx(ctx, func(tx repository.TxStore) error {
		locked, err := tx.GetSubscriptionForUpdate(ctx, sub.ID)
		if err != nil {
			return err
		}
		next, err := svc.nextBoundary(locked)
		if err != nil {
			return err
		}
		want, err := domain.AdvanceBoundary(now.AddDate(0, 0, 25), domain.PeriodKindMonths, 3,
			now.Day(), time.UTC)
		if err != nil {
			return err
		}
		require.Equal(t, want.UTC(), next.UTC(),
			"B_{n+1} 之后按新条款 advance（anchor_day 钳制，不迭代 started_at）")
		return nil
	}))

	// 另一订阅保持原条款：本期同价同周期，MRR 仍须合并；无未收口周期时才整组回退。
	peer := pgSubUserRow(t, repos, "peer@example.com", 0)
	pgSweepDueSubscription(t, repos, peer, plan, domain.SubscriptionSourcePurchase, false, 0, sub.PeriodEnd, 0)
	facts, err := repos.SubscriptionReportFacts(ctx, sub.PeriodStart, sub.PeriodEnd)
	require.NoError(t, err)
	require.Equal(t, []repository.SubscriptionReportMRRRow{
		{PlanID: plan.ID, Name: plan.Name, PeriodKind: domain.PeriodKindDays, PeriodCount: 30, Price: 100, Active: 2},
	}, facts.MRR)
	_, err = repos.SetCycleSettled(ctx, cycle.ID, domain.SubscriptionCloseReasonExpire, 1_000)
	require.NoError(t, err)
	facts, err = repos.SubscriptionReportFacts(ctx, sub.PeriodStart, sub.PeriodEnd)
	require.NoError(t, err)
	require.Equal(t, []repository.SubscriptionReportMRRRow{
		{PlanID: plan.ID, Name: plan.Name, PeriodKind: domain.PeriodKindDays, PeriodCount: 30, Price: 100, Active: 1},
		{PlanID: plan.ID, Name: plan.Name, PeriodKind: domain.PeriodKindMonths, PeriodCount: 3, Price: 5_000, Active: 1},
	}, facts.MRR)
}

// TestRevokeSubscription_PG S7：吊销 = 收口 + 零化授信 + canceled；不扣余额。
func TestRevokeSubscription_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-revoke", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-revoke@example.com", 5_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	_, tempID := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 800)

	revokeAt := time.Now().UTC()
	got, err := svc.RevokeSubscription(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, got.Status)
	require.NotNil(t, got.CanceledAt)

	cycle, err := repos.GetCycle(ctx, sub.ID, 0, 0)
	require.NoError(t, err)
	require.NotNil(t, cycle.SettledAt)
	require.Equal(t, domain.SubscriptionCloseReasonRevoke, *cycle.CloseReason)
	require.Equal(t, int64(800), cycle.UnusedAmount, "作废前的剩余快照")

	grant, err := repos.GetTempBalance(ctx, *tempID)
	require.NoError(t, err)
	require.Zero(t, grant.Amount, "吊销作废未用完授信（不倒扣）")
	// 吊销本身只要求零化，但 `ZeroTempBalance` 把 `expires_at` 一起拨到 now()（升级
	// 的"立即失效"要求同一句 SQL）——这里钉住"两列一起写"，免得哪天有人为了吊销场景
	// 把时间列拆掉。
	require.NotNil(t, grant.ExpiresAt)
	require.WithinDuration(t, revokeAt, *grant.ExpiresAt, time.Second,
		"吊销也把授信行的 expires_at 拨到操作时刻")

	user, err := repos.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, int64(5_000), user.Balance, "不扣余额、不追缴")

	events, err := repos.ListEvents(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionEventRevoked, events[0].Action)

	t.Run("重复吊销幂等", func(t *testing.T) {
		again, err := svc.RevokeSubscription(ctx, sub.ID, 0)
		require.NoError(t, err)
		require.Equal(t, domain.SubscriptionStatusCanceled, again.Status)
	})
}

// TestChangeSubscriptionUpgrade_PG S8/A23/A28：升级折算的每一步 + 时间真值不变 +
// 余额不足整事务回滚 + 降级拒绝。
func TestChangeSubscriptionUpgrade_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 旧套餐：30 天 100 单位（日价 3.33）；新套餐：1 个月 500 单位（日价 16.67）⇒ 升级。
	oldPlan := pgSubPlanRow(t, repos, "pg-up-old", domain.PeriodKindDays, 30, 100, 1_000)
	newPlan := pgSubPlanRow(t, repos, "pg-up-new", domain.PeriodKindMonths, 1, 500, 2_000)
	downPlan := pgSubPlanRow(t, repos, "pg-up-down", domain.PeriodKindDays, 30, 10, 100)

	u := pgSubUserRow(t, repos, "pg-upgrade@example.com", 1_000)
	periodStart := now.AddDate(0, 0, -10) // B_n（名义口径）
	periodEnd := now.AddDate(0, 0, 20)    // B_{n+1}
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: oldPlan.ID,
		PeriodKind: oldPlan.PeriodKind, PeriodCount: oldPlan.PeriodCount,
		Price: oldPlan.Price, Allowance: oldPlan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(),
	})
	// 首期迟到：周期行起点是付款时刻（periodStart+2d），而 subscriptions.period_start
	// 仍是名义 B_0——这正是 S8 要求钉住的 r 口径（bp 的分母用 subscriptions 的列）。
	cycleStart := periodStart.AddDate(0, 0, 2)
	_, tempID := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: oldPlan.ID, PeriodKind: oldPlan.PeriodKind, PeriodCount: oldPlan.PeriodCount,
		Price: oldPlan.Price, Allowance: oldPlan.Allowance,
		PeriodStart: cycleStart, PeriodEnd: periodEnd,
		GrantedAmount: 1_000, ProrationBP: 6666,
	}, 300)

	t.Run("降级 ⇒ 400", func(t *testing.T) {
		_, err := svc.ChangeSubscription(ctx, sub.ID, downPlan.ID, 0)
		require.ErrorIs(t, err, ErrDowngradeNotAllowed)
		require.ErrorIs(t, err, ErrInvalidInput)
	})

	t.Run("升级成功：折算/折抵/实收/条款替换/时间真值不变", func(t *testing.T) {
		upgradeAt := time.Now().UTC()
		got, err := svc.ChangeSubscription(ctx, sub.ID, newPlan.ID, 0)
		require.NoError(t, err)
		require.Equal(t, newPlan.ID, got.PlanID)
		require.Equal(t, int64(500), got.Price)
		require.Equal(t, int64(2_000), got.Allowance)
		require.Equal(t, periodStart.UTC(), got.PeriodStart.UTC(), "时间真值不变（仍是 B_n）")
		require.Equal(t, periodEnd.UTC(), got.PeriodEnd.UTC(), "时间真值不变（仍是 B_{n+1}）")
		require.Equal(t, periodStart.UTC(), got.StartedAt.UTC(), "锚点不变")
		require.Equal(t, periodStart.Day(), got.AnchorDay)

		// 旧周期收口（upgrade），unused 快照 = 收口那一刻授信行剩余。
		old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
		require.NoError(t, err)
		require.NotNil(t, old.SettledAt)
		require.Equal(t, domain.SubscriptionCloseReasonUpgrade, *old.CloseReason)
		require.Equal(t, int64(300), old.UnusedAmount)

		// 旧授信作废（amount=0 **且** expires_at=now：设计 §7.5 的升级要求"权益立即
		// 终止"，只零化会让行以"零额未过期"的形态留到原期末 B_{n+1}）。
		oldGrant, err := repos.GetTempBalance(ctx, *tempID)
		require.NoError(t, err)
		require.Zero(t, oldGrant.Amount)
		require.NotNil(t, oldGrant.ExpiresAt)
		require.WithinDuration(t, upgradeAt, *oldGrant.ExpiresAt, time.Second,
			"旧授信的 expires_at 必须被拨到升级时刻（repo 侧 `ZeroTempBalance` 写 SQL now()）")
		require.True(t, oldGrant.ExpiresAt.Before(periodEnd),
			"原期末 %s 已被升级时刻覆盖", periodEnd.Format(time.RFC3339))

		// 新周期段：同槽、segment+1、一次写齐七个值。
		seg, err := repos.GetCycle(ctx, sub.ID, 0, 1)
		require.NoError(t, err)
		require.NotNil(t, seg)
		require.NotNil(t, seg.ChangeKind)
		require.Equal(t, domain.SubscriptionChangeUpgrade, *seg.ChangeKind)
		// r 口径：bp 分母是 subscriptions.period_start/period_end（30 天），
		// 不是周期行的付款时刻（28 天）⇒ floor(10000×20/30) = 6666。
		require.Equal(t, 6666, seg.ProrationBP,
			"bp 必须按名义口径算（迟到首期的周期行起点不参与）")
		require.Equal(t, domain.GrantedUnits(2_000, 6666), seg.GrantedAmount)
		require.Equal(t, int64(300), seg.CreditDiscount)
		require.Equal(t, int64(34), seg.ChargedAmount, "应收 ceil(500×20/30)=334 − 折抵 300")
		require.Equal(t, periodEnd.UTC(), seg.PeriodEnd.UTC(), "新段期末 = B_{n+1}（边界不变）")
		require.NotNil(t, seg.OrderID, "升级的实收必须进 orders（现金流唯一口径）")
		require.NotNil(t, seg.GrantTempBalanceID)

		// 内部 paid 订单：provider=balance / rate_micro=1e6 / pay_minor=实收/1e7。
		meta, err := repos.SubscriptionOrderMeta(ctx, *seg.OrderID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderKindSubscription, meta.Kind)
		require.NotNil(t, meta.CycleIndex)
		require.Equal(t, 0, *meta.CycleIndex)
		require.NotNil(t, meta.Segment)
		require.Equal(t, 1, *meta.Segment)
		ord, err := repos.GetOrderByID(ctx, *seg.OrderID)
		require.NoError(t, err)
		require.Equal(t, domain.OrderStatusPaid, ord.Status)
		require.Equal(t, domain.ProviderName("balance"), ord.Provider)
		require.Equal(t, "USD", ord.Currency)
		require.Equal(t, int64(1_000_000), ord.RateMicro)
		require.Equal(t, "balance", ord.PayType)
		require.Empty(t, ord.AccountKey)
		require.Equal(t, int64(34)/domain.MoneyUnitsPerCent, ord.PayMinor)
		require.Equal(t, int64(34), ord.CreditMilli)

		// 余额扣款 + 一条 subscription_charge 流水（balance_after 是扣款返回的新余额）。
		user, err := repos.GetUser(ctx, u.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1_000-34), user.Balance)
		logs, _, err := repos.ListUserBalanceLogs(ctx, u.ID, repository.ListQuery{})
		require.NoError(t, err)
		require.Len(t, logs, 1)
		require.Equal(t, domain.BalanceSourceSubscriptionCharge, logs[0].Source)
		require.Equal(t, int64(-34), logs[0].Amount)
		require.Equal(t, user.Balance, logs[0].BalanceAfter)

		// 新授信行：amount = 应发、expires_at = B_{n+1}。
		newGrant, err := repos.GetTempBalance(ctx, *seg.GrantTempBalanceID)
		require.NoError(t, err)
		require.Equal(t, seg.GrantedAmount, newGrant.Amount)
		require.Equal(t, periodEnd.UTC(), newGrant.ExpiresAt.UTC())
	})

	t.Run("第二次升级同一套餐 ⇒ 降级（日价相等）400", func(t *testing.T) {
		_, err := svc.ChangeSubscription(ctx, sub.ID, newPlan.ID, 0)
		require.ErrorIs(t, err, ErrDowngradeNotAllowed, "newRate <= oldRate 是降级判据")
	})
}

func TestSubscriptionReportUpgradeSegments_PG(t *testing.T) {
	ctx := t.Context()
	svc, repos := pgSubSvc(t)
	u := pgSubUserRow(t, repos, "segments@example.com", 5_000)
	base := pgSubPlanRow(t, repos, "base", domain.PeriodKindDays, 30, 100, 1_000)
	end := svc.subscriptionNow().Truncate(time.Microsecond).AddDate(0, 0, 20)
	sub := pgSweepDueSubscription(t, repos, u, base, domain.SubscriptionSourcePurchase, false, 0, end, 300)
	read := func() []repository.SubscriptionReportCloseReasonRow {
		t.Helper()
		// 窗口含期末，不含实际操作时间。
		facts, err := repos.SubscriptionReportFacts(ctx, end, end.AddDate(0, 0, 1))
		require.NoError(t, err)
		return facts.CloseReasons
	}
	change := func(segment int, target *domain.SubscriptionPlan) *domain.SubscriptionCycle {
		t.Helper()
		_, err := svc.ChangeSubscription(ctx, sub.ID, target.ID, 0)
		require.NoError(t, err)
		cycle, err := repos.GetCycle(ctx, sub.ID, 0, segment)
		require.NoError(t, err)
		return cycle
	}

	first := change(1, pgSubPlanRow(t, repos, "first", domain.PeriodKindDays, 30, 500, 2_000))
	upgrade := repository.SubscriptionReportCloseReasonRow{
		Reason: "upgrade", Unused: 300, CreditDiscount: first.CreditDiscount,
		Charged: first.ChargedAmount, Granted: first.GrantedAmount,
	}
	require.Equal(t, []repository.SubscriptionReportCloseReasonRow{upgrade}, read())

	second := change(2, pgSubPlanRow(t, repos, "second", domain.PeriodKindDays, 30, 1_000, 4_000))
	upgrade.Unused += first.GrantedAmount // 首次升级后没有消费；未用额大于本次折抵。
	upgrade.CreditDiscount += second.CreditDiscount
	upgrade.Charged += second.ChargedAmount
	upgrade.Granted += second.GrantedAmount
	require.Equal(t, []repository.SubscriptionReportCloseReasonRow{upgrade}, read())

	_, err := svc.RevokeSubscription(ctx, sub.ID, 0)
	require.NoError(t, err)
	require.Equal(t, []repository.SubscriptionReportCloseReasonRow{
		{Reason: "revoke", Unused: second.GrantedAmount, CreditDiscount: second.CreditDiscount,
			Charged: second.ChargedAmount, Granted: second.GrantedAmount},
		upgrade,
	}, read(), "后继段收口不改写先前两次升级的金额")
}

// TestChangeSubscriptionInsufficientBalance_PG 余额不足 ⇒ 400 且**整事务回滚**。
func TestChangeSubscriptionInsufficientBalance_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	oldPlan := pgSubPlanRow(t, repos, "pg-upb-old", domain.PeriodKindDays, 30, 100, 1_000)
	newPlan := pgSubPlanRow(t, repos, "pg-upb-new", domain.PeriodKindDays, 30, 900, 2_000)
	u := pgSubUserRow(t, repos, "pg-upgrade-broke@example.com", 0) // 余额 0

	periodStart := now.AddDate(0, 0, -10)
	periodEnd := now.AddDate(0, 0, 20)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: oldPlan.ID,
		PeriodKind: oldPlan.PeriodKind, PeriodCount: oldPlan.PeriodCount,
		Price: oldPlan.Price, Allowance: oldPlan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(),
	})
	_, tempID := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: oldPlan.ID, PeriodKind: oldPlan.PeriodKind, PeriodCount: oldPlan.PeriodCount,
		Price: oldPlan.Price, Allowance: oldPlan.Allowance,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 100)

	_, err := svc.ChangeSubscription(ctx, sub.ID, newPlan.ID, 0)
	require.ErrorIs(t, err, ErrInsufficientBalance)
	require.ErrorIs(t, err, ErrInvalidInput)

	// 回滚：条款不变、旧周期未收口、旧授信未被作废、没有新周期段/订单/流水。
	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, oldPlan.ID, after.PlanID, "整事务回滚 ⇒ 条款不变")
	require.Equal(t, int64(100), after.Price)

	old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
	require.NoError(t, err)
	require.Nil(t, old.SettledAt, "旧周期不得被收口")
	grant, err := repos.GetTempBalance(ctx, *tempID)
	require.NoError(t, err)
	require.Equal(t, int64(100), grant.Amount, "旧授信不得被作废")

	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1, "没有新段")
	logs, _, err := repos.ListUserBalanceLogs(ctx, u.ID, repository.ListQuery{})
	require.NoError(t, err)
	require.Empty(t, logs, "没有余额流水")
}

// TestChangeSubscriptionNotActive_PG 前置：非 active / 已过期 ⇒ 409（防零元升级）。
func TestChangeSubscriptionNotActive_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldPlan := pgSubPlanRow(t, repos, "pg-upn-old", domain.PeriodKindDays, 30, 100, 1_000)
	newPlan := pgSubPlanRow(t, repos, "pg-upn-new", domain.PeriodKindDays, 30, 500, 2_000)

	u := pgSubUserRow(t, repos, "pg-upgrade-dead@example.com", 10_000)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: oldPlan.ID,
		PeriodKind: oldPlan.PeriodKind, PeriodCount: oldPlan.PeriodCount,
		Price: oldPlan.Price, Allowance: oldPlan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -40), PeriodStart: now.AddDate(0, 0, -40),
		PeriodEnd: now.AddDate(0, 0, -10), AnchorDay: now.Day(),
	})
	_, err := svc.ChangeSubscription(ctx, sub.ID, newPlan.ID, 0)
	require.ErrorIs(t, err, ErrSubscriptionInactive)
	require.ErrorIs(t, err, ErrConflict)
}

// TestCloseCycleInterleavesFEFO_PG S4/A3：`testBeforeCycleLock/testAfterCycleLock`
// 把 closeCycle × FEFO 的交错做成**确定性**时序（禁 time.Sleep）。
//
// 结局 ②（FEFO 先扣）：吊销持有周期行锁但还没锁授信行时，FEFO 形状的条件扣命中
// ⇒ 收口读到的 unused 是**扣后**值（600），随后零化不倒扣。
func TestCloseCycleInterleavesFEFO_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	now := time.Now().UTC().Truncate(time.Microsecond)

	plan := pgSubPlanRow(t, repos, "pg-fefo-plan", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-fefo@example.com", 0)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	_, tempID := pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 1_000)
	require.NotNil(t, tempID)

	afterLock := make(chan struct{})
	fefoDone := make(chan struct{})
	svc.testAfterCycleLock = func(context.Context) {
		close(afterLock) // 周期行已锁、授信行未锁 —— 交错窗口
		<-fefoDone
	}

	var (
		wg        sync.WaitGroup
		fefoErr   error
		revokeErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-afterLock
		// FEFO 语句的条件扣形状：`UPDATE temp_balances SET amount = amount - $2
		// WHERE id = $1 AND amount >= $2`（billing_settle_sql.go 的 temp 扣减谓词）。
		fefoErr = pgSubExec(ctx, t,
			`UPDATE public.temp_balances SET amount = amount - $2 WHERE id = $1 AND amount >= $2`,
			*tempID, int64(400))
		close(fefoDone)
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, revokeErr = svc.RevokeSubscription(ctx, sub.ID, 0)
	}()
	wg.Wait()

	require.NoError(t, fefoErr)
	require.NoError(t, revokeErr, "交错不得死锁（锁序 cycles → temp → users → subscriptions）")

	cycle, err := repos.GetCycle(ctx, sub.ID, 0, 0)
	require.NoError(t, err)
	require.NotNil(t, cycle.SettledAt)
	require.Equal(t, int64(600), cycle.UnusedAmount,
		"收口在授信行锁之后读金额 ⇒ 拿到 FEFO 扣后的 600（结局 ②）")

	grant, err := repos.GetTempBalance(ctx, *tempID)
	require.NoError(t, err)
	require.Zero(t, grant.Amount, "吊销零化不倒扣（不为负）")
}

// TestCheckoutSubscription_PG S9：pending 行 + 订单同事务、并发双开只有一单、
// 订单字段齐全。
func TestCheckoutSubscription_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-checkout-plan", domain.PeriodKindDays, 30,
		500_000_000, 250_000_000) // 0.5 USD
	u := pgSubUserRow(t, repos, "pg-checkout@example.com", 0)

	res, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
		PlanID: plan.ID, PayType: "alipay",
	})
	require.NoError(t, err)
	require.NotZero(t, res.SubscriptionID)
	require.Contains(t, res.PayURL, "https://pay.example.com/")

	sub, err := repos.GetSubscription(ctx, res.SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusPending, sub.Status)
	require.Equal(t, domain.SubscriptionSourcePurchase, sub.Source)

	meta, err := repos.SubscriptionOrderMeta(ctx, res.Order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderKindSubscription, meta.Kind)
	require.Equal(t, sub.ID, *meta.SubscriptionID)
	require.Equal(t, 0, *meta.CycleIndex)
	require.Equal(t, 0, *meta.Segment)

	ord, err := repos.GetOrderByID(ctx, res.Order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPending, ord.Status)
	require.Equal(t, plan.Price, ord.CreditMilli, "锁价 = plan.price")
	require.Equal(t, "CNY", ord.Currency)
	require.Equal(t, int64(7_200_000), ord.RateMicro)
	require.NotZero(t, ord.CreatedAt)
	require.True(t, ord.ExpiresAt.After(ord.CreatedAt), "expires_at = created_at + ttl")

	t.Run("第二个 checkout ⇒ 409（一人一活跃含 pending）", func(t *testing.T) {
		_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
			PlanID: plan.ID, PayType: "alipay",
		})
		require.ErrorIs(t, err, ErrSubscriptionExists)
	})

	// 双开并发兜底（spec §1「双开并发兜底」/ §8 S9）：胜负由
	// `subscriptions_one_active_user`（pending 在索引内）+ `orders.out_trade_no` UNIQUE
	// 决定，败者可能是 ① 前置的活跃判据（`ErrSubscriptionExists`）② 建行时撞唯一索引
	// （23505 归一成 `ErrConflict` 后由 service 翻成 `ErrSubscriptionExists`）③ 40P01
	// 重试耗尽（`ErrConflict`）。三者都是 **409 类**，所以这里断言的是 409 类
	// （`ErrConflict`；`ErrSubscriptionExists` 是它的 %w 派生），而不是某一个具体哨兵。
	t.Run("并发双开：终态只有一行 pending + 一单", func(t *testing.T) {
		other := pgSubUserRow(t, repos, "pg-checkout-race@example.com", 0)
		const workers = 4
		start := make(chan struct{})
		errs := make([]error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				_, errs[i] = svc.CheckoutSubscription(ctx, other.ID, SubscriptionCheckoutInput{
					PlanID: plan.ID, PayType: "alipay",
				})
			}(i)
		}
		close(start)
		wg.Wait()

		ok, conflict, exists := 0, 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrConflict):
				conflict++
				if errors.Is(err, ErrSubscriptionExists) {
					exists++
				}
			default:
				require.NoError(t, err, "并发下只允许成功或 409 类")
			}
		}
		require.Equal(t, 1, ok, "只有一个并发 checkout 成功")
		require.Equal(t, workers-1, conflict, "败者全部是 409 类")
		require.GreaterOrEqual(t, exists, 1,
			"至少一个败者命中 `ErrSubscriptionExists`（活跃判据或 23505 翻译）；"+
				"纯 40P01 耗尽只应在极端调度下出现")

		rows, total, err := repos.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{UserID: other.ID})
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Len(t, rows, 1)
	})
}

// TestCheckoutPayURLFailure_PG S9 的签 URL 失败面：`BuildPayURL` 报错 ⇒ 关单 +
// pending 行 canceled（`canceled_at=now`）+ 事件 `checkout_payurl_failed` + **一次**
// publish（spec §1：失败补偿是独立事务，不能被主事务吞掉）。
func TestCheckoutPayURLFailure_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos, pr := pgSubCheckoutSvcWith(t, subFailPayURLProvider{
		subTestProvider{name: "subpay"},
	})
	plan := pgSubPlanRow(t, repos, "pg-checkout-signfail", domain.PeriodKindDays, 30,
		500_000_000, 250_000_000)
	u := pgSubUserRow(t, repos, "pg-checkout-signfail@example.com", 0)

	_, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
		PlanID: plan.ID, PayType: "alipay",
	})
	require.ErrorIs(t, err, ErrUnavailable, "签名失败是 503 类（渠道不可用）")

	// 订阅行：pending ⇒ canceled，且 canceled_at 必写（否则它继续占一人一活跃名额）。
	subs, total, err := repos.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{UserID: u.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, total, "预建的 pending 行留着做审计，不清库")
	require.Len(t, subs, 1)
	require.Equal(t, domain.SubscriptionStatusCanceled, subs[0].Status)
	require.NotNil(t, subs[0].CanceledAt, "canceled_at 必须写")
	require.Equal(t, domain.SubscriptionSourcePurchase, subs[0].Source)

	// 订单：必须已经关单（不能留 pending 让网关对一张签不出 URL 的单无限重试）。
	pending, err := repos.GetPendingOrderBySubscription(ctx, subs[0].ID)
	require.NoError(t, err)
	require.Nil(t, pending, "签 URL 失败的单必须被关掉")
	orders, total, err := repos.ListOrders(ctx, inputmodel.OrderQuery{UserID: u.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, orders, 1)
	require.Equal(t, domain.OrderStatusClosed, orders[0].Status, "订单被 CloseOrder 关单")

	// 事件：`checkout_payurl_failed`（且只此一条）。
	actions := pgSubEventActions(t, repos, subs[0].ID)
	require.Equal(t, []string{domain.SubscriptionEventCheckoutPayURLFailed}, actions)

	// 发布：补偿路径恰好一条 `{Users:true}`（主路径在签 URL 之前就返回了）。
	require.Equal(t, 1, pr.total(), "失败面只发布一次")
	ch := pr.last()
	require.NotNil(t, ch)
	require.True(t, ch.Users)
}

// 在远端建单与绑定之间用独立数据库操作抢先关单、绑定或履约；补偿只能动自己关掉的未绑定单。
func TestHostedCheckoutCleanupPG(t *testing.T) {
	ctx := context.Background()
	p := &hostedProvider{subTestProvider: subTestProvider{name: "subpay"}}
	svc, repos, pub := pgSubCheckoutSvcWith(t, p)
	plan := pgSubPlanRow(t, repos, "hosted", domain.PeriodKindDays, 30, domain.MoneyUnitsPerUSD, domain.MoneyUnitsPerUSD)
	for _, scenario := range []string{"cancel", "equal", "longer", "closed", "bound", "paid", "active"} {
		t.Run(scenario, func(t *testing.T) {
			user := pgSubUserRow(t, repos, scenario+"@example.com", 0)
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			before := pub.total()
			var orderID, subID int64
			creates := 0
			p.create = func(remoteCtx context.Context, req domain.PayRequest) (domain.Checkout, error) {
				creates++
				rows, _, err := repos.ListOrders(ctx, inputmodel.OrderQuery{OutTradeNo: req.OutTradeNo})
				require.NoError(t, err)
				require.Len(t, rows, 1, "外部调用前主事务必须已经提交")
				o := rows[0]
				meta, err := repos.SubscriptionOrderMeta(ctx, o.ID)
				require.NoError(t, err)
				orderID, subID = o.ID, *meta.SubscriptionID
				c := domain.Checkout{TradeNo: "new-trade", ExpiresAt: o.ExpiresAt.Add(-time.Minute)}
				switch scenario {
				case "cancel":
					cancel()
					require.ErrorIs(t, remoteCtx.Err(), context.Canceled)
					return domain.Checkout{}, remoteCtx.Err()
				case "equal":
					c.ExpiresAt = o.ExpiresAt
				case "longer":
					c.ExpiresAt = o.ExpiresAt.Add(time.Second)
				case "closed":
					reason := domain.OrderFailReasonForced
					closed, err := repos.CloseOrder(ctx, orderID, &reason)
					require.NoError(t, err)
					require.NotNil(t, closed)
					require.Equal(t, domain.OrderStatusClosed, closed.Status)
				case "bound", "paid":
					won, err := repos.BindOrderCheckout(ctx, orderID, domain.Checkout{TradeNo: "T-sub", ExpiresAt: c.ExpiresAt})
					require.NoError(t, err)
					require.True(t, won)
					if scenario == "paid" {
						for i := range 2 {
							already, err := svc.CompleteOrder(ctx, subPaidInput(o))
							require.NoError(t, err)
							require.Equal(t, i > 0, already)
						}
					}
				case "active":
					require.NoError(t, repos.UpdateSubscriptionStatus(ctx, subID, domain.SubscriptionStatusActive))
					return domain.Checkout{}, errors.New("private failure")
				}
				return c, nil
			}
			res, err := svc.CheckoutSubscription(callCtx, user.ID, SubscriptionCheckoutInput{PlanID: plan.ID, PayType: "alipay"})
			require.Nil(t, res)
			require.ErrorIs(t, err, ErrUnavailable)
			require.EqualError(t, err, "service: unavailable: checkout failed")
			require.Equal(t, 1, creates)
			o, err := repos.GetOrderByID(ctx, orderID)
			require.NoError(t, err)
			sub, err := repos.GetSubscription(ctx, subID)
			require.NoError(t, err)
			actions := pgSubEventActions(t, repos, subID)
			switch scenario {
			case "cancel", "equal", "longer":
				require.Nil(t, o.TradeNo)
				require.Equal(t, domain.OrderStatusClosed, o.Status)
				require.Equal(t, domain.SubscriptionStatusCanceled, sub.Status)
				require.NotNil(t, sub.CanceledAt)
				require.Equal(t, []string{domain.SubscriptionEventCheckoutPayURLFailed}, actions)
				require.Equal(t, 1, pub.total()-before)
				require.True(t, pub.last().Users)
				require.False(t, pub.last().Keys)
				return
			case "closed":
				require.Equal(t, domain.OrderFailReasonForced, *o.FailReason)
				require.Equal(t, domain.SubscriptionStatusPending, sub.Status)
			case "bound":
				require.Equal(t, "T-sub", *o.TradeNo)
				require.Equal(t, domain.OrderStatusPending, o.Status)
				require.Equal(t, domain.SubscriptionStatusPending, sub.Status)
			case "paid":
				require.Equal(t, "T-sub", *o.TradeNo)
				require.Equal(t, domain.OrderStatusPaid, o.Status)
				require.Equal(t, domain.SubscriptionStatusActive, sub.Status)
				cycles, err := repos.ListCycles(ctx, subID)
				require.NoError(t, err)
				require.Len(t, cycles, 1)
				require.NotContains(t, actions, domain.SubscriptionEventCheckoutPayURLFailed)
				require.Equal(t, 1, pub.total()-before)
				require.True(t, pub.last().Keys)
				return
			case "active":
				require.Equal(t, domain.OrderStatusClosed, o.Status)
				require.Equal(t, domain.SubscriptionStatusActive, sub.Status)
			}
			require.Nil(t, sub.CanceledAt)
			require.Empty(t, actions)
			require.Equal(t, before, pub.total())
		})
	}
}

// TestCheckoutAbandonedCleanup_PG S9 的弃单清理：未决订单过期后，下一次 checkout
// 必须把陈旧的 purchase-pending 行置 canceled（`checkout_abandoned`）再走新单。
func TestCheckoutAbandonedCleanup_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-checkout-abandon", domain.PeriodKindDays, 30,
		500_000_000, 250_000_000)
	u := pgSubUserRow(t, repos, "pg-checkout-abandon@example.com", 0)

	first, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
		PlanID: plan.ID, PayType: "alipay",
	})
	require.NoError(t, err)
	require.NoError(t, pgSubExec(ctx, t,
		`UPDATE public.orders SET expires_at = now() - interval '1 minute' WHERE id = $1`,
		first.Order.ID))

	second, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
		PlanID: plan.ID, PayType: "alipay",
	})
	require.NoError(t, err, "陈旧 pending 行被清理后不再占一人一活跃名额")
	require.NotEqual(t, first.SubscriptionID, second.SubscriptionID, "新单是另一行 pending")

	old, err := repos.GetSubscription(ctx, first.SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, old.Status)
	require.NotNil(t, old.CanceledAt, "清理必须写 canceled_at")

	fresh, err := repos.GetSubscription(ctx, second.SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusPending, fresh.Status)

	require.Equal(t, []string{domain.SubscriptionEventCheckoutAbandoned},
		pgSubEventActions(t, repos, first.SubscriptionID),
		"清理写一条 checkout_abandoned（新行没有事件）")

	// 允许清理的前提是「没有有效未决单」——第一张单已被拨到过去。
	pend, err := repos.GetPendingOrderBySubscription(ctx, second.SubscriptionID)
	require.NoError(t, err)
	require.NotNil(t, pend)
	require.True(t, pend.ExpiresAt.After(time.Now().UTC()))
}

// ---------- 履约（S10 / A8） ----------

// pgSubOrderSeq 订单号序列（每张单唯一；形状 `P{UTC 时间}{10 位数字}`）。
var pgSubOrderSeq atomic.Int64

// pgSubSeedOrder 种一张**未决**订阅单（指向已存在的订阅行与槽号）。
func pgSubSeedOrder(t *testing.T, repos *repository.Repository, subID, userID int64, slot, segment int, credit int64) *domain.Order {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	no := fmt.Sprintf("P%s%010d", now.Format("20060102150405"), pgSubOrderSeq.Add(1))
	o, err := repos.CreateSubscriptionOrder(context.Background(), &domain.Order{
		OutTradeNo: no, UserID: userID, Provider: domain.ProviderName("subpay"),
		AccountKey: "subpay_main", Status: domain.OrderStatusPending,
		CreditMilli: credit, PayMinor: 100, Currency: "CNY", RateMicro: 7_200_000,
		PayType: "alipay", CreatedAt: now, ExpiresAt: now.Add(30 * time.Minute),
		Kind: domain.OrderKindSubscription, SubscriptionID: &subID,
		CycleIndex: &slot, Segment: &segment,
	})
	require.NoError(t, err)
	return o
}

// subPaidInput 与订单快照对齐的成功通知（四验必须全过）。
func subPaidInput(o *domain.Order) CompleteInput {
	return CompleteInput{
		Provider: o.Provider, AccountKey: o.AccountKey, OutTradeNo: o.OutTradeNo,
		TradeNo: "T-sub", MoneyMinor: o.PayMinor, PaidCurrency: o.Currency,
		Status: domain.NotifyStatusPaid,
	}
}

// pgSubEventActions 取事件动作序列（新→旧）。
func pgSubEventActions(t *testing.T, repos *repository.Repository, subID int64) []string {
	t.Helper()
	events, err := repos.ListEvents(context.Background(), subID, 0)
	require.NoError(t, err)
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Action)
	}
	return out
}

// pgSubEventReason 取某个 action 最近一条事件的 `detail.reason`（分支判定用：
// ④ 写 `subscription_expired`，②′c 写 `slot_ahead_of_grid`，②′d 写
// `slot_behind_issued`——只看 action 分不清 ②′d 与 ④，两者都是 `late_payment_manual`）。
func pgSubEventReason(t *testing.T, repos *repository.Repository, subID int64, action string) string {
	t.Helper()
	events, err := repos.ListEvents(context.Background(), subID, 0)
	require.NoError(t, err)
	for _, e := range events {
		if e.Action != action {
			continue
		}
		var detail map[string]any
		require.NoError(t, json.Unmarshal(e.Detail, &detail))
		reason, _ := detail["reason"].(string)
		return reason
	}
	require.FailNow(t, "subscription event not found", "action=%q sub=%d", action, subID)
	return ""
}

// TestFulfillFirstOrder_PG ② 采购首单：issue(n=0) + 置 paid + 不入账余额。
func TestFulfillFirstOrder_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-plan", domain.PeriodKindDays, 30,
		500_000_000, 250_000_000)
	u := pgSubUserRow(t, repos, "pg-fulfil@example.com", 0)

	res, err := svc.CheckoutSubscription(ctx, u.ID, SubscriptionCheckoutInput{
		PlanID: plan.ID, PayType: "alipay",
	})
	require.NoError(t, err)

	already, err := svc.CompleteOrder(ctx, subPaidInput(res.Order))
	require.NoError(t, err)
	require.False(t, already, "首次履约不是幂等重放")

	ord, err := repos.GetOrderByID(ctx, res.Order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, ord.Status)
	require.Nil(t, ord.RedemptionCodeID, "订阅单必须置 NULL 兑换码（否则第二单撞唯一索引）")
	require.NotNil(t, ord.PaidAt)

	sub, err := repos.GetSubscription(ctx, res.SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusActive, sub.Status, "采购首单把 pending 行转 active")

	cycles, err := repos.ListCycles(ctx, res.SubscriptionID)
	require.NoError(t, err)
	require.Len(t, cycles, 1)
	require.Equal(t, 0, cycles[0].CycleIndex)
	require.NotNil(t, cycles[0].OrderID)
	require.Equal(t, res.Order.ID, *cycles[0].OrderID, "槽号取 meta，且回填本单")
	require.Equal(t, plan.Price, cycles[0].ChargedAmount, "采购周期的实收 = 订单金额")
	require.NotNil(t, cycles[0].GrantTempBalanceID)

	user, err := repos.GetUser(ctx, u.ID)
	require.NoError(t, err)
	require.Zero(t, user.Balance, "订阅单不入账余额（钱买的是条款）")

	logs, _, err := repos.ListUserBalanceLogs(ctx, u.ID, repository.ListQuery{})
	require.NoError(t, err)
	require.Empty(t, logs, "订阅单不产生余额流水")

	t.Run("重放走既有 paid 幂等分支", func(t *testing.T) {
		again, err := svc.CompleteOrder(ctx, subPaidInput(res.Order))
		require.NoError(t, err)
		require.True(t, again)
		rows, err := repos.ListCycles(ctx, res.SubscriptionID)
		require.NoError(t, err)
		require.Len(t, rows, 1, "不二次发放")
	})
}

// TestFulfillFirstOrderPeriodElapsed_PG ② skipped：付款拖过整期 ⇒ paid + 两个事件
// + 行置 canceled（canceled_at 必写）。
func TestFulfillFirstOrderPeriodElapsed_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-late-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-late@example.com", 0)

	// 预建的 purchase-pending 行：整期已经在过去（checkout 时刻 + 100 天前）。
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -100), PeriodStart: now.AddDate(0, 0, -100),
		PeriodEnd: now.AddDate(0, 0, -70), AnchorDay: now.Day(),
	})
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, 100)

	already, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	require.False(t, already)

	ord, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, ord.Status, "钱已到账 ⇒ 必须置 paid（防网关无限重试）")

	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusCanceled, after.Status)
	require.NotNil(t, after.CanceledAt, "canceled_at 必写（否则下次 recomputeStatus 按 NULL 派生）")

	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Empty(t, cycles, "整期已过 ⇒ 不发授信")

	actions := pgSubEventActions(t, repos, sub.ID)
	require.Contains(t, actions, domain.SubscriptionEventCycleSkipped)
	require.Contains(t, actions, domain.SubscriptionEventLatePaymentManual)
	require.Contains(t, actions, domain.SubscriptionEventPaymentUnfulfilled)
}

// TestFulfillDoublePay_PG ③ 同槽已有 cycle ⇒ paid + double_pay（不二次发放）。
func TestFulfillDoublePay_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-dup-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-dup@example.com", 0)

	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	// 槽 0 已被**另一张**订单发放。
	//
	// 0024：同槽同段只允许**一张** pending 单（`orders_one_pending_segment`）⇒ 这张
	// "已发放"的历史单必须先迁出 pending，才能再种下面那张待付单。
	other := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, 100)
	require.NoError(t, repos.MarkOrderPaidNoCode(ctx, other.ID, "T-dup-other", nil))
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000, OrderID: &other.ID,
	}, 1_000)
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)
	require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventDoublePay)
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1, "双付不产生第二行周期")
}

// TestFulfillEarlyPayment_PG ②′b 提前付款 ⇒ paid + early_payment（发放交给 sweep）。
func TestFulfillEarlyPayment_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-early-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-early@example.com", 0)

	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 1_000)
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)
	require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventEarlyPayment)
	// ②′b 与 ②′c 都写 `early_payment`，用 reason 区分：②′b = 提前付款（等 sweep），
	// ②′c = 槽号跑在网格前面（防御）。
	require.Equal(t, "paid_before_period_end",
		pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventEarlyPayment))
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1, "提前付款不发放（等边界 sweep）")
}

// TestFulfillRenewal_PG ②′a 到点续费：先收口上一期再在 meta 槽发放。
func TestFulfillRenewal_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-renew-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-renew@example.com", 0)

	// `period_end <= now` 且派生状态仍是 `grace` ⇒ 自动续费开着且还在宽限窗内。
	// （auto_renew 关掉的订阅在期末就落 `expired`，那时到账的续费单走 ④
	//  ——"含宽限用尽后补付"——而不是 ②′a。）
	periodStart := now.AddDate(0, 0, -31)
	periodEnd := now.AddDate(0, 0, -1)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: 5,
		Status: domain.SubscriptionStatusGrace, Source: domain.SubscriptionSourcePurchase,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: now.Day(), AutoRenew: true,
	})
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: periodStart, PeriodEnd: periodEnd,
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 1_000)
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)

	old, err := repos.GetCycle(ctx, sub.ID, 0, 0)
	require.NoError(t, err)
	require.NotNil(t, old.SettledAt, "收口点唯一：下一周期发放前")
	require.Equal(t, domain.SubscriptionCloseReasonExpire, *old.CloseReason)

	fresh, err := repos.GetCycle(ctx, sub.ID, 1, 0)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NotNil(t, fresh.OrderID)
	require.Equal(t, order.ID, *fresh.OrderID)
	require.Equal(t, int64(100), fresh.ChargedAmount, "续费周期实收 = 订单金额")
	require.Less(t, fresh.ProrationBP, 10000, "迟到 ⇒ 本期折算")

	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, periodEnd.UTC(), after.PeriodStart.UTC())
	require.Equal(t, periodEnd.AddDate(0, 0, 30).UTC(), after.PeriodEnd.UTC())
}

// TestFulfillSlotIssuedByThisOrder_PG ① 该槽的周期行由**本单**产生 ⇒ 置 paid +
// alreadyPaid=true，不二次发放（spec §1 履约分支 ①，S10 的"手工构造库状态另测"）。
//
// 正常路径走不到这里：建周期行与置 paid 在同一事务里，重放会被外层「订单已 paid」的
// 幂等分支拦下（`CompleteOrder` 的 switch）。因此夹具手工把 (槽 0, 段 0) 的
// `order_id` 指向这张**仍是 pending** 的单。
func TestFulfillSlotIssuedByThisOrder_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-same-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-same@example.com", 0)

	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 0, 0, 100)
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000, OrderID: &order.ID,
	}, 1_000)

	already, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	require.True(t, already,
		"① 与「本期已发放」等价：外层据此跳过 inv/publish（分支内不得重复发布）")

	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)
	require.Nil(t, paid.RedemptionCodeID)

	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1, "不二次发放")
	require.NotNil(t, cycles[0].GrantTempBalanceID)

	// ① 不是"无法发放"：没有 double_pay，也没有 late_payment_manual。
	actions := pgSubEventActions(t, repos, sub.ID)
	require.NotContains(t, actions, domain.SubscriptionEventDoublePay)
	require.NotContains(t, actions, domain.SubscriptionEventLatePaymentManual)
}

// TestFulfillSlotAheadOfGrid_PG ②′c（防御）`meta.cycleIndex > NextCycleIndex` ⇒
// 只置 paid + `early_payment`（不发放）。
func TestFulfillSlotAheadOfGrid_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-ahead-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-ahead@example.com", 0)

	// active、当期未结束；槽 0 已发放 ⇒ NextCycleIndex = 1，而这张单写着槽 2。
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -5), PeriodStart: now.AddDate(0, 0, -5),
		PeriodEnd: now.AddDate(0, 0, 25), AnchorDay: now.Day(),
	})
	pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
		SubscriptionID: sub.ID, CycleIndex: 0, Segment: 0,
		PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		PeriodStart: now.AddDate(0, 0, -5), PeriodEnd: now.AddDate(0, 0, 25),
		GrantedAmount: 1_000, ProrationBP: 10000,
	}, 1_000)
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 2, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status, "已收款无法发放也必须置 paid")

	require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventEarlyPayment)
	require.Equal(t, "slot_ahead_of_grid",
		pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventEarlyPayment),
		"②′c 的 reason 必须与 ②′b（paid_before_period_end）可区分")
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1, "防御分支不发放")
}

// TestFulfillLateRenewalAcrossGrid_PG ②′d（跨整期）active/grace 且
// `meta.cycleIndex < NextCycleIndex` ⇒ 只置 paid + `late_payment_manual`（不发放）。
//
// 夹具要点（这是旧的 `TestFulfillLatePayment` 分不清的那一格）：
//   - 订阅必须**派生 active/grace**（`auto_renew=true` + `grace_days>0`、`period_end`
//     刚过 ⇒ grace）。若夹具派生成 `expired`，④ 会先把它截走，永远测不到 ②′d；
//   - 槽号必须有**空洞**（这里 0 与 2 存在、1 缺失），否则 ③（同槽已有周期行）先命中。
//     空洞只能手工构造：正常发放取 `m = max(next-1, 0)`，槽号只能是 `m` 或 `m+1`，不会连续跳格。
func TestFulfillLateRenewalAcrossGrid_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-grid-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-grid@example.com", 0)

	periodStart := now.AddDate(0, 0, -61)
	periodEnd := now.AddDate(0, 0, -1) // 刚过期末 + 5 天宽限 ⇒ grace
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance, GraceDays: 5,
		Status: domain.SubscriptionStatusGrace, Source: domain.SubscriptionSourcePurchase,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: periodStart.Day(), AutoRenew: true,
	})
	for _, idx := range []int{0, 2} {
		pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
			SubscriptionID: sub.ID, CycleIndex: idx, Segment: 0,
			PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			PeriodStart:   periodEnd.AddDate(0, 0, -30*(3-idx)),
			PeriodEnd:     periodEnd.AddDate(0, 0, -30*(2-idx)),
			GrantedAmount: 1_000, ProrationBP: 10000,
		}, 1_000)
	}
	// NextCycleIndex = 3；这张单是槽 1 的，而槽 1 从未发放 ⇒ ②′d。
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status, "已收款无法发放也必须置 paid")
	require.Equal(t, "slot_behind_issued",
		pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventLatePaymentManual),
		"②′d 的 reason 必须与 ④（subscription_expired）可区分")
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 2, "跨整期不补发")
}

// TestFulfillLatePayment_PG ④ 续费单落到**终态**订阅 ⇒ paid + late_payment_manual
// （不复活、不发放）。
//
// 与 ②′d 的区别就在状态派生：`auto_renew=false` 的订阅在 `period_end` 那一刻就派生
// `expired`（不白拿 grace_days），所以"到点续费"到了这里只会走 ④；②′d 需要
// active/grace（见 `TestFulfillLateRenewalAcrossGrid_PG`）。
func TestFulfillLatePayment_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-stale-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-stale@example.com", 0)

	periodStart := now.AddDate(0, 0, -35)
	periodEnd := now.AddDate(0, 0, -5)
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusActive, Source: domain.SubscriptionSourcePurchase,
		StartedAt: periodStart, PeriodStart: periodStart, PeriodEnd: periodEnd,
		AnchorDay: now.Day(),
	})
	// 槽 0 与槽 1 都已发放 ⇒ NextCycleIndex = 2；这张单是槽 1 的（跨整期）。
	for i := range 2 {
		pgSubSeedCycle(t, repos, &domain.SubscriptionCycle{
			SubscriptionID: sub.ID, CycleIndex: i, Segment: 0,
			PlanID: plan.ID, PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
			Price: plan.Price, Allowance: plan.Allowance,
			PeriodStart: periodStart.AddDate(0, 0, 30*i), PeriodEnd: periodEnd.AddDate(0, 0, 30*i),
			GrantedAmount: 1_000, ProrationBP: 10000,
		}, 1_000)
	}
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status, "已收款无法发放也必须置 paid")
	require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventLatePaymentManual)
	// ④ 必须先于 ③：这张单的槽 1 **已有**周期行（正是 ③ `double_pay` 的形态），但订阅
	// 已派生 `expired` ⇒ 走 ④（不复活）。用 reason 把两条 409 类分支钉开：
	// ④ 写 `subscription_expired`，②′d 写 `slot_behind_issued`，③ 写 `double_pay`。
	require.Equal(t, "subscription_expired",
		pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventLatePaymentManual))
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 2, "不新建周期行")
}

// TestFulfillTerminalSubscription_PG ④ 终态 ⇒ paid + late_payment_manual（不复活）。
func TestFulfillTerminalSubscription_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-dead-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	u := pgSubUserRow(t, repos, "pg-fulfil-dead@example.com", 0)

	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: u.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusExpired, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.AddDate(0, 0, -70), PeriodStart: now.AddDate(0, 0, -70),
		PeriodEnd: now.AddDate(0, 0, -40), AnchorDay: now.Day(),
	})
	order := pgSubSeedOrder(t, repos, sub.ID, u.ID, 1, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err)
	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)

	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusExpired, after.Status, "不复活")
	require.Contains(t, pgSubEventActions(t, repos, sub.ID), domain.SubscriptionEventLatePaymentManual)
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Empty(t, cycles, "不新建（orders 无条款快照列，MVP 不自动重购）")
}

// TestFulfillMissingSubscription_PG meta.subID == nil ⇒ 只置 paid + WARN，不建行、
// 不写事件（`subscription_events.subscription_id` 是 NOT NULL）。
func TestFulfillMissingSubscription_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	u := pgSubUserRow(t, repos, "pg-fulfil-orphan@example.com", 0)

	no := fmt.Sprintf("P%s%010d", time.Now().UTC().Format("20060102150405"), pgSubOrderSeq.Add(1))
	conn, err := pgx.Connect(ctx, pgtest.Clone(t))
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	_, err = conn.Exec(ctx,
		`INSERT INTO public.orders
			(out_trade_no, user_id, provider, account_key, status, credit_milli, pay_minor,
			 currency, rate_micro, pay_type, created_at, expires_at, kind,
			 subscription_id, cycle_index, segment)
		 VALUES ($1, $2, 'subpay', 'subpay_main', 'pending', 100, 100, 'CNY', 7200000,
			 'alipay', now(), now() + interval '30 minutes', 'subscription', NULL, 0, 0)`, no, u.ID)
	require.NoError(t, err)

	ord, err := repos.GetOrderByID(ctx, func() int64 {
		var id int64
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT id FROM public.orders WHERE out_trade_no = $1`, no).Scan(&id))
		return id
	}())
	require.NoError(t, err)

	_, err = svc.CompleteOrder(ctx, CompleteInput{
		Provider: ord.Provider, AccountKey: ord.AccountKey, OutTradeNo: ord.OutTradeNo,
		TradeNo: "T-orphan", MoneyMinor: ord.PayMinor, PaidCurrency: ord.Currency,
		Status: domain.NotifyStatusPaid,
	})
	require.NoError(t, err, "不得返回 ErrInternal（异常/历史数据只置 paid + WARN）")

	after, err := repos.GetOrderByID(ctx, ord.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, after.Status)
	require.Nil(t, after.RedemptionCodeID)
}

// TestFulfillUserMismatch_PG 订单用户 ≠ 订阅行用户（脏数据）⇒ paid +
// `late_payment_manual`，**不发放**：把 A 的订阅当成 B 的订单履约会给出跨用户授信。
func TestFulfillUserMismatch_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubCheckoutSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-fulfil-mismatch-plan", domain.PeriodKindDays, 30, 100, 1_000)
	now := time.Now().UTC().Truncate(time.Microsecond)
	owner := pgSubUserRow(t, repos, "pg-fulfil-mismatch-owner@example.com", 0)
	payer := pgSubUserRow(t, repos, "pg-fulfil-mismatch-payer@example.com", 0)

	// 订阅行属于 owner；订单却挂在 payer 名下（checkout 绝无可能产出这种形态：
	// 两行在同一事务里成对创建）。
	sub := pgSubSeed(t, repos, &domain.Subscription{
		UserID: owner.ID, PlanID: plan.ID,
		PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
		Price: plan.Price, Allowance: plan.Allowance,
		Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
		StartedAt: now.Add(-time.Hour), PeriodStart: now.Add(-time.Hour),
		PeriodEnd: now.AddDate(0, 0, 29), AnchorDay: now.Day(),
	})
	order := pgSubSeedOrder(t, repos, sub.ID, payer.ID, 0, 0, 100)

	_, err := svc.CompleteOrder(ctx, subPaidInput(order))
	require.NoError(t, err, "已收款必须止损（置 paid），不得返回 5xx 让网关无限重试")

	paid, err := repos.GetOrderByID(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrderStatusPaid, paid.Status)

	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Empty(t, cycles, "跨用户不一致 ⇒ 不发放任何周期")

	after, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, domain.SubscriptionStatusPending, after.Status, "不误激活他人订阅")
	require.Equal(t, "user_mismatch",
		pgSubEventReason(t, repos, sub.ID, domain.SubscriptionEventLatePaymentManual))
}

// TestCycleSnapshot_PG S12：周期行条款快照与 subscriptions 当前条款分离；
// 两种 change_kind 可表达；unused_amount 只做报表。
func TestCycleSnapshot_PG(t *testing.T) {
	ctx := context.Background()
	svc, repos := pgSubSvc(t)
	plan := pgSubPlanRow(t, repos, "pg-snapshot-plan", domain.PeriodKindDays, 30, 100, 1_000)
	u := pgSubUserRow(t, repos, "pg-snapshot@example.com", 0)
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 首期不满整周期 ⇒ change_kind='initial_partial'。
	sub, err := svc.CreateSubscription(ctx, AdminSubscriptionInput{
		UserID: u.ID, PlanID: plan.ID, StartsAt: now.AddDate(0, 0, -10),
	})
	require.NoError(t, err)
	cycles, err := repos.ListCycles(ctx, sub.ID)
	require.NoError(t, err)
	require.Len(t, cycles, 1)
	require.NotNil(t, cycles[0].ChangeKind)
	require.Equal(t, domain.SubscriptionChangeInitialPartial, *cycles[0].ChangeKind,
		"n==0 且 bp<10000 ⇒ initial_partial")
	require.Less(t, cycles[0].ProrationBP, 10000)
	require.Equal(t, domain.GrantedUnits(1_000, cycles[0].ProrationBP), cycles[0].GrantedAmount)

	// 改条款只动 subscriptions：周期行仍是发放当时的快照。
	_, err = svc.PatchSubscriptionTerms(ctx, sub.ID, SubscriptionTermsInput{
		PeriodKind: domain.PeriodKindDays, PeriodCount: 90,
		Price: 9_999, Allowance: 8_888, GraceDays: 1,
	}, 0)
	require.NoError(t, err)
	snap, err := repos.GetCycle(ctx, sub.ID, 0, 0)
	require.NoError(t, err)
	require.Equal(t, plan.PeriodCount, snap.PeriodCount, "周期行条款是快照")
	require.Equal(t, plan.Allowance, snap.Allowance)
	require.Equal(t, plan.Price, snap.Price)

	current, err := repos.GetSubscription(ctx, sub.ID)
	require.NoError(t, err)
	require.Equal(t, 90, current.PeriodCount, "当前条款已替换")
	require.Equal(t, int64(8_888), current.Allowance)
}
