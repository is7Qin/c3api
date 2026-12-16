// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 订阅运营报表的服务层用例（任务 spec `subscription-reports` §8 的 F1/F2/F4 证据；
// 设计 `subscription-plans` v14 §12）。
//
// 分工：窗口判定、MRR 的整数换算（`mrrX10000` + `math/big.Int`）、比例/折抵/生命
// 周期的折叠全在本文件；SQL 的谓词与真库数值在 `internal/repository` 的
// `pg_subscription_report_test.go`；HTTP 的形状（含手写 400 的字节）在
// `internal/handler/subscription_reports_test.go`。
//
// 时间一律注入（`statsNow`）：`as_of` 恒 now 的断言不得依赖墙钟。

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/settingssnap"
)

// SubscriptionReportFacts `fakeStore` 的报表读面缺省实现（让测试替身满足 `Store`）：
// 空事实。需要控制事实/记录窗口的用例用 subReportStore 覆盖它。
func (f *fakeStore) SubscriptionReportFacts(context.Context, time.Time, time.Time) (*repository.SubscriptionReportFacts, error) {
	return &repository.SubscriptionReportFacts{}, nil
}

// subReportStore 报表读面的服务替身：其余方法沿用 fakeStore，只替换七段事实查询
// （并记录服务层传下来的窗口——「窗口只在服务层裁定」的断言面）。
type subReportStore struct {
	*fakeStore
	facts   *repository.SubscriptionReportFacts
	err     error
	windows [][2]time.Time
}

func (s *subReportStore) SubscriptionReportFacts(_ context.Context, from, to time.Time) (*repository.SubscriptionReportFacts, error) {
	s.windows = append(s.windows, [2]time.Time{from, to})
	if s.err != nil {
		return nil, s.err
	}
	if s.facts == nil {
		return &repository.SubscriptionReportFacts{}, nil
	}
	cp := *s.facts
	return &cp, nil
}

// subReportFixedNow 报表用例的固定时点（as_of / 缺省 to 的基准）。
var subReportFixedNow = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

// newSubReportService 造「报表替身 + 固定时钟 + 可选运行时上限」的 Service。
// maxDays <= 0 ⇒ 不写设置（读缺省 365）。
func newSubReportService(t *testing.T, maxDays int64, facts *repository.SubscriptionReportFacts) (*Service, *subReportStore) {
	t.Helper()
	ctx := context.Background()
	base := newFakeStore()
	if maxDays > 0 {
		_, err := base.SetSetting(ctx, domain.SettingSubscriptionReportMaxDays,
			domain.SettingTypeNumber, strconv.FormatInt(maxDays, 10))
		require.NoError(t, err)
	}
	snap := settingssnap.New(base, nil)
	require.NoError(t, snap.Load(ctx))
	store := &subReportStore{fakeStore: base, facts: facts}
	svc := &Service{store: store, settings: snap}
	svc.statsNow = func() time.Time { return subReportFixedNow }
	return svc, store
}

// TestSubscriptionReportWindow 窗口门的**唯一**语义（spec §4.2/§5）：
//
//	to 缺省 = now；from 缺省 = to − min(30d, max_days)；to 必须严格晚于 from；
//	跨度 > max_days ⇒ *ReportWindowError（handler 手写 400 + max_days）；
//	to 允许未来；`as_of` 恒 now 且与窗口 to 独立。
func TestSubscriptionReportWindow(t *testing.T) {
	ctx := context.Background()
	at := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return &v
	}

	t.Run("缺省窗口 = now ∓ 30 天（上限 365）", func(t *testing.T) {
		svc, store := newSubReportService(t, 0, nil)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Len(t, store.windows, 1)
		require.Equal(t, subReportFixedNow, rep.Window.To, "to 缺省 = now")
		require.Equal(t, subReportFixedNow.AddDate(0, 0, -30), rep.Window.From, "from 缺省 = to − 30d")
		require.Equal(t, 365, rep.Window.MaxDays, "上限缺省 = registry 默认 365")
		require.Equal(t, subReportFixedNow, rep.AsOf, "as_of 恒 now")
		require.Equal(t, rep.Window.From, store.windows[0][0], "服务层传下去的窗口 = 响应窗口")
		require.Equal(t, rep.Window.To, store.windows[0][1])
	})

	t.Run("缺省窗口被 max_days 夹住（缺省请求绝不 400）", func(t *testing.T) {
		svc, _ := newSubReportService(t, 7, nil)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Equal(t, subReportFixedNow.AddDate(0, 0, -7), rep.Window.From, "from 缺省 = to − min(30d, max_days)")
		require.Equal(t, 7, rep.Window.MaxDays)
	})

	t.Run("显式窗口回显 + to 允许未来", func(t *testing.T) {
		svc, _ := newSubReportService(t, 365, nil)
		from, to := at("2027-01-01T00:00:00Z"), at("2027-02-01T00:00:00Z")
		rep, err := svc.GetSubscriptionReport(ctx, from, to)
		require.NoError(t, err)
		require.Equal(t, *from, rep.Window.From)
		require.Equal(t, *to, rep.Window.To)
		require.Equal(t, subReportFixedNow, rep.AsOf, "as_of 不随窗口 to 变化（时点量恒 now）")
	})

	t.Run("只给 to：from = to − 30d", func(t *testing.T) {
		svc, _ := newSubReportService(t, 365, nil)
		to := at("2026-08-24T00:00:00Z")
		rep, err := svc.GetSubscriptionReport(ctx, nil, to)
		require.NoError(t, err)
		require.Equal(t, to.AddDate(0, 0, -30).UTC(), rep.Window.From)
	})

	t.Run("跨度恰等于上限 ⇒ 通过", func(t *testing.T) {
		svc, _ := newSubReportService(t, 10, nil)
		from, to := at("2026-12-01T00:00:00Z"), at("2026-12-11T00:00:00Z")
		_, err := svc.GetSubscriptionReport(ctx, from, to)
		require.NoError(t, err)
	})

	t.Run("跨度超上限 ⇒ ReportWindowError（带 max_days）", func(t *testing.T) {
		svc, _ := newSubReportService(t, 10, nil)
		from, to := at("2026-12-01T00:00:00Z"), at("2026-12-11T00:00:01Z")
		_, err := svc.GetSubscriptionReport(ctx, from, to)
		require.Error(t, err)
		var werr *ReportWindowError
		require.True(t, errors.As(err, &werr), "必须是 ReportWindowError（handler 据此手写 400）")
		require.Equal(t, 10, werr.MaxDays)
		require.Equal(t, "subscription report window exceeds max days", werr.Error(), "文案是契约（shape 测试钉字节）")
		require.True(t, errors.Is(err, ErrInvalidInput), "兜底也必须映射 400（Unwrap）")
	})

	t.Run("to <= from ⇒ 400 通用错误（无 max_days）", func(t *testing.T) {
		svc, _ := newSubReportService(t, 365, nil)
		equal := at("2026-12-10T00:00:00Z")
		_, err := svc.GetSubscriptionReport(ctx, equal, equal)
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrInvalidInput), "空窗口是输入错误（400），不是窗口超限")
		var werr *ReportWindowError
		require.False(t, errors.As(err, &werr), "相等窗口不得落成超限体（否则会白送 max_days）")

		from, to := at("2026-12-11T00:00:00Z"), at("2026-12-10T00:00:00Z")
		_, err = svc.GetSubscriptionReport(ctx, from, to)
		require.True(t, errors.Is(err, ErrInvalidInput), "倒序窗口同样是 400")
	})

	t.Run("上限脏值（200000 天）被业务上界夹到 36500：缺省 30 天不 400", func(t *testing.T) {
		// 注册表只约束 HTTP 写入（Min 1，无 Max）⇒ 库里的脏值可能极大。
		// 没有上界时 `time.Duration(maxDays)*24*time.Hour` 在 ~106752 天处回绕成
		// 负数，窗口判定随之失真（任意窗口都被判成超限）。
		svc, _ := newSubReportService(t, 200000, nil)
		require.Equal(t, 36500, svc.subscriptionReportMaxDays(), "读取后必须夹到业务上界")
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err, "缺省请求（30 天）绝不 400")
		require.Equal(t, subReportFixedNow.AddDate(0, 0, -subscriptionReportDefaultDays), rep.Window.From)
		require.Equal(t, subscriptionReportMaxWindowDays, rep.Window.MaxDays, "回显的是生效上限，不是库里的脏值")
	})

	t.Run("上界 +1 天（36501）⇒ ReportWindowError 且 max_days=36500", func(t *testing.T) {
		svc, _ := newSubReportService(t, 200000, nil)
		from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		to := from.AddDate(0, 0, subscriptionReportMaxWindowDays+1)
		_, err := svc.GetSubscriptionReport(ctx, &from, &to)
		require.Error(t, err)
		var werr *ReportWindowError
		require.True(t, errors.As(err, &werr), "超上界必须落成可映射 400 的类型化错误")
		require.Equal(t, subscriptionReportMaxWindowDays, werr.MaxDays,
			"错误体里的上限是**生效值**（36500），前端据此收敛选择器")
	})

	t.Run("上界本身（36500 天）恰等 ⇒ 通过", func(t *testing.T) {
		svc, _ := newSubReportService(t, 200000, nil)
		from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		to := from.AddDate(0, 0, subscriptionReportMaxWindowDays)
		rep, err := svc.GetSubscriptionReport(ctx, &from, &to)
		require.NoError(t, err, "恰等上界是合法的最大窗口")
		require.Equal(t, subscriptionReportMaxWindowDays, rep.Window.MaxDays)
	})

	t.Run("上界以下的自定义上限不受影响（90 天）", func(t *testing.T) {
		svc, _ := newSubReportService(t, 90, nil)
		require.Equal(t, 90, svc.subscriptionReportMaxDays(), "正常范围内的设置原样生效")
	})

	t.Run("自定义上限生效（运行时设置，不写死 365）", func(t *testing.T) {
		svc, _ := newSubReportService(t, 90, nil)
		from, to := at("2026-09-01T00:00:00Z"), at("2026-10-01T00:00:00Z")
		rep, err := svc.GetSubscriptionReport(ctx, from, to)
		require.NoError(t, err)
		require.Equal(t, 90, rep.Window.MaxDays)
	})

	t.Run("存储失败原样上抛（handler 落 500，不静默返回半份报表）", func(t *testing.T) {
		svc, store := newSubReportService(t, 0, nil)
		store.err = errors.New("boom")
		_, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "boom")
	})
}

// TestSubscriptionReportMRR MRR 的整数换算（spec §1.62 的**逐字公式** + big.Int）。
//
//	months ⇒ price × 120000 / count
//	days   ⇒ price × 304375 / count
//	四舍五入 (a + count/2)/count，最后 ÷ 10⁴ 得到「单位」。
func TestSubscriptionReportMRR(t *testing.T) {
	ctx := context.Background()

	t.Run("months：price×120000/count，按订阅数放大", func(t *testing.T) {
		// 10 USD / 1 月 × 2 个订阅 ⇒ 每订阅 120 USD ⇒ 合计 240 USD。
		facts := &repository.SubscriptionReportFacts{MRR: []repository.SubscriptionReportMRRRow{
			{PlanID: 1, Name: "pro", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
				Price: 10 * domain.MoneyUnitsPerUSD, Active: 2},
		}}
		svc, _ := newSubReportService(t, 0, facts)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Equal(t, int64(240*domain.MoneyUnitsPerUSD), rep.MRR.Total)
		require.Equal(t, int64(240*domain.MoneyUnitsPerUSD), rep.MRR.Plans[0].MRR)
		require.Equal(t, int64(2), rep.MRR.Plans[0].Active)
		require.Equal(t, "pro", rep.MRR.Plans[0].Name)
	})

	t.Run("days：price×304375/count（30.4375 天/月）", func(t *testing.T) {
		// 1 USD / 30 天 ⇒ 1 × 30.4375/30 = 1.014583333… USD = 1_014_583_333 单位。
		facts := &repository.SubscriptionReportFacts{MRR: []repository.SubscriptionReportMRRRow{
			{PlanID: 2, PeriodKind: domain.PeriodKindDays, PeriodCount: 30,
				Price: domain.MoneyUnitsPerUSD, Active: 1},
		}}
		svc, _ := newSubReportService(t, 0, facts)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Equal(t, int64(1_014_583_333), rep.MRR.Total)
	})

	t.Run("四舍五入：余数 ≥ count/2 进位", func(t *testing.T) {
		// price=1（单位）, months, count=7 ⇒ 120000/7 = 17142.857 ⇒ 17143 ×10⁻⁴ 单位。
		// 17143/10⁴ = 1 单位（整数），所以这里直接断言中间量的取整行为：
		// 用 count=7 + 足够大的 price 让余数可见。
		// price=7 单位 ⇒ 7×120000/7 = 120000（整除，无余数）；
		// 改用 price=1、count=3：120000/3 = 40000（整除）；
		// 余数进位用例：price=1、count=7 与 price=1000、count=7:
		//   1000×120000/7 = 17_142_857.14 ⇒ 17_142_857（进位后）
		x := subscriptionMRRX10000(1000, domain.PeriodKindMonths, 7, 1)
		require.Equal(t, "17142857", x.String(), "四舍五入 (a + count/2)/count")
		x = subscriptionMRRX10000(1000, domain.PeriodKindDays, 7, 1)
		require.Equal(t, "43482143", x.String(), "1000×304375/7 = 43_482_142.857 ⇒ 43_482_143")
	})

	t.Run("big.Int：price 上界 ×120000 溢出 int64 仍正确", func(t *testing.T) {
		// price = 1e16 单位（$10,000,000，subscriptionAmountMax）× 120000 = 1.2e21
		// —— int64 会溢出成负数；big.Int 得到 1.2e17 单位 = $120,000,000。
		facts := &repository.SubscriptionReportFacts{MRR: []repository.SubscriptionReportMRRRow{
			{PlanID: 3, Name: "enterprise", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1,
				Price: 10_000_000_000_000_000, Active: 1},
		}}
		svc, _ := newSubReportService(t, 0, facts)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Equal(t, int64(120_000_000_000_000_000), rep.MRR.Total,
			"1e16 × 120000 / 1 / 1e4 = 1.2e17 单位（$120M）")
		require.Positive(t, rep.MRR.Total, "big.Int 路径不得溢出成负数")
	})

	t.Run("同套餐多条款分组聚合 + 缺名回填 #<id>", func(t *testing.T) {
		facts := &repository.SubscriptionReportFacts{MRR: []repository.SubscriptionReportMRRRow{
			{PlanID: 5, Name: "", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1, Price: domain.MoneyUnitsPerUSD, Active: 1},
			{PlanID: 5, Name: "", PeriodKind: domain.PeriodKindMonths, PeriodCount: 12, Price: 100 * domain.MoneyUnitsPerUSD, Active: 1},
			{PlanID: 7, Name: "basic", PeriodKind: domain.PeriodKindMonths, PeriodCount: 1, Price: 0, Active: 3},
		}}
		svc, _ := newSubReportService(t, 0, facts)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Len(t, rep.MRR.Plans, 2, "零价套餐也保留行（mrr 0 + active 是在期订阅数）")
		require.Equal(t, int64(5), rep.MRR.Plans[0].PlanID)
		require.Equal(t, "#5", rep.MRR.Plans[0].Name, "套餐名缺失显示 #<id>")
		// 1 USD/月 ⇒ 12 USD；100 USD/年(count=12) ⇒ 100×120000/12/1e4 = 100 USD。
		require.Equal(t, int64(112*domain.MoneyUnitsPerUSD), rep.MRR.Plans[0].MRR)
		require.Equal(t, int64(2), rep.MRR.Plans[0].Active, "两行分组的订阅数合并")
		require.Equal(t, int64(7), rep.MRR.Plans[1].PlanID)
		require.Zero(t, rep.MRR.Plans[1].MRR, "免费套餐的 MRR = 0")
		require.Equal(t, int64(3), rep.MRR.Plans[1].Active, "但订阅数必须回显")
	})

	t.Run("空数据 ⇒ 零值 + 空数组", func(t *testing.T) {
		svc, _ := newSubReportService(t, 0, nil)
		rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
		require.NoError(t, err)
		require.Zero(t, rep.MRR.Total)
		require.NotNil(t, rep.MRR.Plans)
		require.Empty(t, rep.MRR.Plans)
	})
}

// TestSubscriptionReportCreditUsage 使用率的推断口径：分母 = Σgranted（已折算），
// 分子 = **max(Σgranted − Σunused, 0)**（先累加两个总和再相减）；分母 0 ⇒ 0；
// 逐 plan 列的"已用"仍按行夹零（unused > granted 的异常行显示 0）。
func TestSubscriptionReportCreditUsage(t *testing.T) {
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD
	facts := &repository.SubscriptionReportFacts{CreditUsage: []repository.SubscriptionReportCreditRow{
		{PlanID: 1, Name: "pro", Granted: 1000 * u, Unused: 200 * u},
		{PlanID: 2, Name: "", Granted: 0, Unused: 0},
	}}
	svc, _ := newSubReportService(t, 0, facts)
	rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)

	require.Equal(t, int64(1000*u), rep.CreditUsage.Granted, "分母 = Σgranted（已含 proration 折算，不再乘）")
	require.Equal(t, int64(800*u), rep.CreditUsage.Used, "分子 = Σgranted − Σunused")
	require.Equal(t, 8000, rep.CreditUsage.RatioBP, "800/1000 = 8000 bp")
	require.Len(t, rep.CreditUsage.Plans, 2)
	require.Equal(t, 8000, rep.CreditUsage.Plans[0].RatioBP)
	require.Equal(t, "#2", rep.CreditUsage.Plans[1].Name)
	require.Zero(t, rep.CreditUsage.Plans[1].RatioBP, "分母 0 ⇒ 0（不是 100%）")

	// 异常行（unused > granted）：**逐 plan 列**的已用按 0（不出现负金额与负比例），
	// 但总量按两个总和相减 ⇒ 异常行的负值不会把别的套餐的已用量"补"没。
	facts = &repository.SubscriptionReportFacts{CreditUsage: []repository.SubscriptionReportCreditRow{
		{PlanID: 3, Name: "anomaly", Granted: 100, Unused: 150},
	}}
	svc, _ = newSubReportService(t, 0, facts)
	rep, err = svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Zero(t, rep.CreditUsage.Used, "Σunused > Σgranted ⇒ 总计已用按 0（负数没有语义）")
	require.Zero(t, rep.CreditUsage.RatioBP)
	require.Equal(t, int64(100), rep.CreditUsage.Granted, "分母仍如实回显")
	require.Zero(t, rep.CreditUsage.Plans[0].Used, "逐 plan 列同样夹零")

	// 总量口径的判据：一行异常 + 一行正常。逐行夹零再相加会得到 0 + 100 = 100
	// （ratio 5000bp），而「Σgranted − Σunused」= 200 − 150 = 50（ratio 2500bp）。
	// 后者才与分母同口径（分子/分母来自同一组总和）。
	facts = &repository.SubscriptionReportFacts{CreditUsage: []repository.SubscriptionReportCreditRow{
		{PlanID: 4, Name: "anomaly", Granted: 100, Unused: 150},
		{PlanID: 5, Name: "healthy", Granted: 100, Unused: 0},
	}}
	svc, _ = newSubReportService(t, 0, facts)
	rep, err = svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(200), rep.CreditUsage.Granted)
	require.Equal(t, int64(50), rep.CreditUsage.Used,
		"先累加再相减：200 − 150 = 50（逐行夹零相加会得到 100）")
	require.Equal(t, 2500, rep.CreditUsage.RatioBP)
	require.Zero(t, rep.CreditUsage.Plans[0].Used, "异常行逐 plan 仍显示 0")
	require.Equal(t, int64(100), rep.CreditUsage.Plans[1].Used)
}

// TestSubscriptionReportCloseReasons 收口原因分组：三个原因固定存在；升级组
// granted/charged/discount 分列；未知原因不进契约面。
func TestSubscriptionReportCloseReasons(t *testing.T) {
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD
	facts := &repository.SubscriptionReportFacts{CloseReasons: []repository.SubscriptionReportCloseReasonRow{
		{Reason: "expire", Unused: 10 * u, Granted: 100 * u, Charged: 90 * u},
		{Reason: "revoke", Unused: 20 * u},
		{Reason: "upgrade", Unused: 30 * u, CreditDiscount: 40 * u, Charged: 50 * u, Granted: 60 * u},
		{Reason: "future_reason", Unused: 999 * u},
	}}
	svc, _ := newSubReportService(t, 0, facts)
	rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(10*u), rep.CloseReasons.Expire.Unused)
	require.Equal(t, int64(20*u), rep.CloseReasons.Revoke.Unused)
	require.Equal(t, int64(30*u), rep.CloseReasons.Upgrade.Unused)
	require.Equal(t, int64(40*u), rep.CloseReasons.Upgrade.CreditDiscount)
	require.Equal(t, int64(50*u), rep.CloseReasons.Upgrade.Charged)
	require.Equal(t, int64(60*u), rep.CloseReasons.Upgrade.Granted)
	require.NotEqual(t, rep.CloseReasons.Upgrade.Granted, rep.CloseReasons.Upgrade.Charged,
		"升级组 granted ≠ charged 是正常状态（分列而非合并）")

	// 缺数据的组是零值而不是缺键（契约 required 三段）。
	svc, _ = newSubReportService(t, 0, nil)
	rep, err = svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Zero(t, rep.CloseReasons.Expire.Unused)
	require.Zero(t, rep.CloseReasons.Revoke.Unused)
	require.Zero(t, rep.CloseReasons.Upgrade.Unused)
}

// TestSubscriptionReportLifecycle 活跃/终止：状态计数映射、终止率、近似标志。
func TestSubscriptionReportLifecycle(t *testing.T) {
	ctx := context.Background()
	facts := &repository.SubscriptionReportFacts{
		StatusCounts: []repository.SubscriptionReportStatusRow{
			{Status: "active", Count: 3},
			{Status: "grace", Count: 2},
			{Status: "pending", Count: 1},
			{Status: "canceled", Count: 4},
			{Status: "expired", Count: 9},
		},
		Terminated:  2,
		OpeningBase: 8,
	}
	svc, _ := newSubReportService(t, 0, facts)
	rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(3), rep.Lifecycle.Active)
	require.Equal(t, int64(2), rep.Lifecycle.Grace)
	require.Equal(t, int64(1), rep.Lifecycle.Pending)
	require.Equal(t, int64(4), rep.Lifecycle.Canceled)
	require.Equal(t, int64(2), rep.Lifecycle.Terminated)
	require.Equal(t, int64(8), rep.Lifecycle.OpeningBase)
	require.Equal(t, 2500, rep.Lifecycle.ChurnBP, "2/8 = 2500 bp")
	require.True(t, rep.Lifecycle.Approximate, "终止率/期初分母是近似（disclaimer 第 4 条）")

	// 期初分母 0 ⇒ 终止率 0（不是 100%、不是 NaN）。
	facts = &repository.SubscriptionReportFacts{Terminated: 5}
	svc, _ = newSubReportService(t, 0, facts)
	rep, err = svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Zero(t, rep.Lifecycle.ChurnBP)
	require.Equal(t, int64(5), rep.Lifecycle.Terminated, "分母为 0 时终止数仍然回显")
}

// TestSubscriptionReportCashFlowAndDisclaimer 现金流日桶 + 总额（同源不重算）与四条声明。
func TestSubscriptionReportCashFlowAndDisclaimer(t *testing.T) {
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD
	facts := &repository.SubscriptionReportFacts{
		CashFlow: []repository.SubscriptionReportCashFlowDay{
			{Day: "2026-12-01", Amount: 10 * u},
			{Day: "2026-12-02", Amount: 5 * u},
		},
	}
	svc, _ := newSubReportService(t, 0, facts)
	rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Len(t, rep.CashFlow.Buckets, 2)
	require.Equal(t, "2026-12-01", rep.CashFlow.Buckets[0].Date)
	require.Equal(t, int64(15*u), rep.CashFlow.Total, "总额 = 日桶之和（同源）")

	require.Len(t, rep.Disclaimer, 4, "disclaimer 恒四条（spec §1.62）")
	for i, s := range rep.Disclaimer {
		require.NotEmpty(t, s, "第 %d 条声明不得为空", i+1)
	}
	require.Contains(t, rep.Disclaimer[0], "inferred", "第 1 条：使用率是推断，与用量明细无归因")
	require.Contains(t, rep.Disclaimer[1], "combined total", "第 2 条：赠送/兑换码只能到合计")
	require.Contains(t, rep.Disclaimer[2], "upgrade", "第 3 条：升级 granted ≠ charged 正常")
	require.Contains(t, rep.Disclaimer[3], "approximations", "第 4 条：终止率/期初分母近似")
}

// TestSubscriptionReportPlanDistribution 套餐分布：窗口内周期行按套餐聚合，名称缺失回填。
func TestSubscriptionReportPlanDistribution(t *testing.T) {
	ctx := context.Background()
	const u = domain.MoneyUnitsPerUSD
	facts := &repository.SubscriptionReportFacts{PlanDistribution: []repository.SubscriptionReportPlanRow{
		{PlanID: 1, Name: "pro", Cycles: 3, Granted: 30 * u},
		{PlanID: 2, Name: "", Cycles: 1, Granted: 5 * u},
	}}
	svc, _ := newSubReportService(t, 0, facts)
	rep, err := svc.GetSubscriptionReport(ctx, nil, nil)
	require.NoError(t, err)
	require.Len(t, rep.PlanDistribution, 2)
	require.Equal(t, "pro", rep.PlanDistribution[0].Name)
	require.Equal(t, int64(3), rep.PlanDistribution[0].Cycles)
	require.Equal(t, int64(30*u), rep.PlanDistribution[0].Granted)
	require.Equal(t, "#2", rep.PlanDistribution[1].Name)
}

// TestSubscriptionReportPlanNameFallback 套餐名回填的判据只有一处（软删左连接在
// repository；服务层只判空）。
func TestSubscriptionReportPlanNameFallback(t *testing.T) {
	require.Equal(t, "pro", subscriptionPlanName(1, "pro"))
	require.Equal(t, "#42", subscriptionPlanName(42, ""))
}

// TestSubscriptionRatioBPSaturates 比例换算的溢出路径：非 int64 结果饱和到 MaxInt32
// （数据异常时也不得回绕成负数——负比例在 UI 上会被读成"负的使用率"）。
func TestSubscriptionRatioBPSaturates(t *testing.T) {
	require.Zero(t, subscriptionRatioBP(0, 100))
	require.Zero(t, subscriptionRatioBP(5, 0))
	require.Equal(t, 10000, subscriptionRatioBP(100, 100))
	require.Equal(t, 2500, subscriptionRatioBP(1, 4))
	// 乘法溢出路径：num 极大 ⇒ 饱和（不是负数/回绕）。
	require.Equal(t, 2147483647, subscriptionRatioBP(1<<62, 3))
}

// TestSubscriptionSaturatingAdd 报表聚合的饱和加法（正溢出夹到 MaxInt64）。
func TestSubscriptionSaturatingAdd(t *testing.T) {
	require.Equal(t, int64(3), saturatingAddInt64(1, 2))
	require.Equal(t, int64(1<<63-1), saturatingAddInt64(1<<63-1, 1))
	require.Equal(t, int64(-1<<63), saturatingAddInt64(-1<<63, -1))
}
