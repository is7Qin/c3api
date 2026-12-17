// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// subscription_report.go 是订阅**运营报表**的业务面（任务 spec
// `subscription-reports` §1.2/§4.2；设计 `subscription-plans` v14 §12/§16）。
//
// # 六组口径（设计 §12 逐字，口径不可互相反推）
//
//  1. **现金流**：`orders(kind='subscription', status='paid')` 按 `paid_at` 的 UTC
//     日桶求和。年付会在付款月形成尖峰——那是现金流的定义，不是"收入平滑"。
//  2. **MRR**：`status ∈ {active,grace}` 的订阅取**同一未收口周期的价格与周期条款**
//     （无未收口周期时整组回退到 `subscriptions`），按月/日两种周期条款归一。
//     时点量、**与窗口无关**（`as_of = now`）。
//  3. **套餐分布**：`subscription_cycles` 按 `plan_id` + `period_end ∈ [from,to)`
//     计数与 $\Sigma granted$（含未收口周期：问的是"这一窗卖出了什么"）。
//  4. **授信使用率**：分母 = $\Sigma granted\_amount$（**已含 proration 折算，禁止
//     再乘一次**）；分子 = $\max(\Sigma granted\_amount - \Sigma unused\_amount, 0)$
//     （收口快照；**先累加两个总和再相减**，不是逐 plan 夹零后相加）。**只统计已收口
//     周期**——未收口周期的 `unused_amount` 恒为 0，计入会把使用率假报成 100%。
//  5. **未用/吊销/升级折抵**：按 `close_reason` 分组；`upgrade` 组取旧段未用额与同槽
//     下一段的折抵、实收、授信，`granted` 与 `charged` **分列**（折算/折抵后可不等）。
//  6. **活跃/终止**：当前状态计数（时点）+ 终止数/期初分母（**近似**，见
//     `subscriptionReportLifecycle` 与 disclaimer 第 4 条）。
//
// # MRR 的整数口径（spec §1.62：`mrrX10000` + `math/big.Int`）
//
// `price` 是内部**单位**（1e-9 USD，上界 `subscriptionAmountMax` = 1e16）⇒
// `price×120000` 上界 1.2e21 **超过 int64**，float64 又不精确 ⇒ 必须用 `math/big.Int`
// 做乘法与除法，四舍五入 `(a + count/2)/count`。中间量 `mrrX10000` 的量纲是
// **单位×10⁴**：除以 10⁴ 得到"单位"，再由 handler 走 `UnitsToUSD`。
//
// 归一因子（设计 §12 的 `price×12÷count` / `price×30.4375÷count`）：
//
//	months ⇒ price × 120000 / count   （120000 = 12 个月 × 10⁴）
//	days   ⇒ price × 304375 / count   （304375 = 30.4375 天/月 × 10⁴）
//
// ⚠ 口径提示（不是 bug 修正，见实现的报告）：设计 §12 给的是这两条**逐字公式**；
// 两者对"月"的归一化不同（months 档乘了 12，days 档乘的是每月天数），因此跨周期类型
// 的绝对值不可直接比较。spec 冻结了公式，本实现照抄并在 `TestSubscriptionReportMRR`
// 里逐字钉住——改公式是 spec 级裁决，不是实现期自由。
//
// # 窗口（唯一入口，K17 先例）
//
// `from`/`to` 可缺省：`to` 缺省 = now，`from` 缺省 = `to − min(30d, max_days)`。
// `to` 必须严格晚于 `from`（否则 400）；跨度 > `subscription.report_max_days` ⇒
// `ReportWindowError`（handler `errors.As` 后手写 400 并回带 `max_days`——照 K17 的
// `StatsDaysError` 先例，但**不复用那个类型**：它是另一个端点的机读契约）。
// `to` 允许在未来；`as_of`（MRR/生命周期）恒为 now，与窗口 `to` 独立。

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// ReportWindowError 订阅报表窗口越界的线缆载体（spec §4.2）。
//
// 为什么定义在 service 而不在 `internal/service/errors`：httpface 不能 import
// service（会成环），所以它的 `WriteServiceErr` 认不出本类型；本 op 的 400 由 handler
// 手写（这是**唯一**允许的手写 400，理由就是需要在错误体里附加 `max_days`）。
// `Unwrap` 指向 `ErrInvalidInput` ⇒ 万一漏了 handler 的 errors.As 分支，仍落 400
// （只是少了 `max_days` 字段），不会退化成 500。
type ReportWindowError struct {
	// MaxDays 运行时上限（= `subscription.report_max_days`）。
	MaxDays int
}

// Error 固定文案（handler 的 shape 测试逐字节钉住）。
func (e *ReportWindowError) Error() string { return "subscription report window exceeds max days" }

// Unwrap 见类型注释（兜底映射 400）。
func (e *ReportWindowError) Unwrap() error { return ErrInvalidInput }

const (
	// subscriptionReportDefaultDays 缺省窗口天数（spec §4.2：`from = to − min(30d,max)`）。
	subscriptionReportDefaultDays = 30
	// subscriptionReportFallbackMaxDays 设置缺失/脏值（<= 0）时的上限回落
	// （与 settings 注册表的默认值 365 同源）。
	subscriptionReportFallbackMaxDays = 365
	// subscriptionReportMinMaxDays 上限的托底（注册表 Min=1：库里的脏值不得把窗口
	// 判成"永远 400"——照 sweep 的 `minSubscriptionSweepIntervalSeconds` 同款纪律）。
	subscriptionReportMinMaxDays = 1
	// subscriptionReportMaxWindowDays 上限的**业务上界**（36500 天 = 100 年）。
	//
	// 为什么需要它：窗口判定用 `time.Duration(maxDays) * 24 * time.Hour`，而
	// time.Duration 是 int64 纳秒 ⇒ 约 106752 天起回绕成负数（`effTo.Sub(effFrom)
	// > 负数` 恒真 ⇒ 任意窗口都被判成超限，且 `ReportWindowError.MaxDays` 会是那个
	// 回绕值）。注册表只约束 HTTP 写入（Min 1，无 Max），库里的脏值仍可能极大 ⇒
	// 在读取后夹一次上界（100 年已远大于任何真实运营窗口）。
	subscriptionReportMaxWindowDays = 36500

	// subscriptionMRRMonthsFactor months 周期的 MRR×10⁴ 归一因子（12 × 10⁴）。
	subscriptionMRRMonthsFactor int64 = 120000
	// subscriptionMRRDaysFactor days 周期的 MRR×10⁴ 归一因子（30.4375 × 10⁴）。
	subscriptionMRRDaysFactor int64 = 304375
	// subscriptionMRRScale MRR×10⁴ 的标度（除以它得到"单位"）。
	subscriptionMRRScale int64 = 10000
)

// subscriptionReportDisclaimer 口径诚实声明（设计 §12 的四条；spec §1.62 逐字要求）。
//
// 服务端返回**英文**正文（网关的线上语言；前端原样渲染，避免"响应文案 + i18n 文案"
// 两份会漂移的事实源）。四条的顺序是契约（spec §4.1 的数组形态）。
var subscriptionReportDisclaimer = []string{
	"Credit usage is inferred from the credit lines (granted minus unused at close); it has no attribution to request-level usage logs.",
	"If gifted or redeemed credits coexist with subscription grants, the inference can only reach the combined total.",
	"An upgrade cycle's granted and charged amounts differ by design (proration and credit offset); the report keeps them in separate columns.",
	"Termination rate and the opening base are approximations: status is a current derived carrier, history is rebuilt from cycles and cancellation times, and events outside the retention window cannot be audited.",
}

// SubscriptionReportStore 订阅报表的只读端口（嵌入 `Store`）。
//
// 单独成面而**不**塞进 `SubscriptionStore`：报表是纯只读的运营视图，与订阅写面
// （套餐/订阅/周期的 CRUD 与事务）没有共享语义；分开也让 handler 测试的替身只需
// 实现这一个方法。
type SubscriptionReportStore interface {
	// SubscriptionReportFacts 七段只读事实（窗口 `[from, to)`）。
	SubscriptionReportFacts(ctx context.Context, from, to time.Time) (*repository.SubscriptionReportFacts, error)
}

// SubscriptionReport 报表响应（金额字段一律内部**单位**；handler 走 UnitsToUSD）。
type SubscriptionReport struct {
	// Window 实际生效的窗口（回显；`MaxDays` 是本次判定的运行时上限）。
	Window SubscriptionReportWindow
	// AsOf MRR/生命周期的时点（恒 now，与窗口 `to` 独立）。
	AsOf time.Time
	// CashFlow 现金流（UTC 日桶）。
	CashFlow SubscriptionReportCashFlow
	// MRR 月度经常性收入的归一值（时点量）。
	MRR SubscriptionReportMRR
	// PlanDistribution 窗口内按套餐的周期分布（含未收口周期）。
	PlanDistribution []SubscriptionReportPlanShare
	// CreditUsage 授信使用率（窗口内**已收口**周期；推断口径）。
	CreditUsage SubscriptionReportCreditUsage
	// CloseReasons 未用/吊销/升级折抵（窗口内已收口周期，按原因分组）。
	CloseReasons SubscriptionReportCloseReasons
	// Lifecycle 活跃/终止（当前时点 + 窗口内终止近似）。
	Lifecycle SubscriptionReportLifecycle
	// Disclaimer 口径诚实声明（恒四条）。
	Disclaimer []string
}

// SubscriptionReportWindow 生效窗口（半开 `[From, To)`）。
type SubscriptionReportWindow struct {
	From    time.Time
	To      time.Time
	MaxDays int
}

// SubscriptionReportCashFlow 现金流段。
type SubscriptionReportCashFlow struct {
	// Total 窗口内 paid 订阅订单的授信额之和（单位）。
	Total int64
	// Buckets 逐 UTC 日的现金流（升序）。
	Buckets []SubscriptionReportCashFlowBucket
}

// SubscriptionReportCashFlowBucket 一个 UTC 日桶。
type SubscriptionReportCashFlowBucket struct {
	// Date `YYYY-MM-DD`（UTC 日历日）。
	Date string
	// Amount 当日金额（单位）。
	Amount int64
}

// SubscriptionReportMRR MRR 段（时点量）。
type SubscriptionReportMRR struct {
	// Total 全部在期订阅的 MRR 之和（单位）。
	Total int64
	// Plans 按套餐聚合（plan_id 升序）。
	Plans []SubscriptionReportMRRPlan
}

// SubscriptionReportMRRPlan 单个套餐的 MRR。
type SubscriptionReportMRRPlan struct {
	PlanID int64
	// Name 套餐名（软删仍可读；行缺失时 service 填 `#<id>`）。
	Name string
	// MRR 该套餐的 MRR（单位）。
	MRR int64
	// Active 该套餐在期（active/grace）的订阅数。
	Active int64
}

// SubscriptionReportPlanShare 套餐分布的一段。
type SubscriptionReportPlanShare struct {
	PlanID  int64
	Name    string
	Cycles  int64
	Granted int64
}

// SubscriptionReportCreditUsage 授信使用率段（推断口径）。
type SubscriptionReportCreditUsage struct {
	// Granted 窗口内已收口周期的授信额之和（单位，已含 proration 折算）。
	Granted int64
	// Used Granted − Σ unused（单位）。
	Used int64
	// RatioBP 使用率（万分数；分母 0 ⇒ 0）。
	RatioBP int
	// Plans 按套餐聚合（plan_id 升序）。
	Plans []SubscriptionReportCreditPlan
}

// SubscriptionReportCreditPlan 单个套餐的授信使用率。
type SubscriptionReportCreditPlan struct {
	PlanID  int64
	Name    string
	Granted int64
	Used    int64
	RatioBP int
}

// SubscriptionReportCloseReasons 收口原因分组（三个原因固定存在，缺数据即零值）。
type SubscriptionReportCloseReasons struct {
	// Expire 自然到期分组（只展示未用额度）。
	Expire SubscriptionReportCloseGroup
	// Revoke 吊销/立即终止分组（只展示未用额度）。
	Revoke SubscriptionReportCloseGroup
	// Upgrade 周期内升级分组（granted 与 charged **分列**）。
	Upgrade SubscriptionReportUpgradeGroup
}

// SubscriptionReportCloseGroup `expire`/`revoke` 分组（契约只展示未用额度）。
type SubscriptionReportCloseGroup struct {
	// Unused 收口时未用完的授信（单位）。
	Unused int64
}

// SubscriptionReportUpgradeGroup 升级分组（四个金额并列）。
type SubscriptionReportUpgradeGroup struct {
	// Unused 旧周期收口的未用额度（单位）。
	Unused int64
	// CreditDiscount 旧授信未用余额的抵扣（单位）。
	CreditDiscount int64
	// Charged 本期实收（单位；免单 = 0）。
	Charged int64
	// Granted 本期发放额（单位；按 proration 折算后）。
	Granted int64
}

// SubscriptionReportLifecycle 活跃/终止段（近似口径）。
type SubscriptionReportLifecycle struct {
	// Active/Grace/Pending/Canceled 当前时点的状态计数（`as_of = now`）。
	Active   int64
	Grace    int64
	Pending  int64
	Canceled int64
	// Terminated 窗口内终止数（近似：取消时间 ∪ expired 终态的期末）。
	Terminated int64
	// OpeningBase 期初分母（近似：`from` 时刻在期内的 distinct 订阅数）。
	OpeningBase int64
	// ChurnBP 终止率（万分数；分母 0 ⇒ 0）。
	ChurnBP int
	// Approximate 恒 true：终止率与期初分母是重建的近似值（disclaimer 第 4 条）。
	Approximate bool
}

// GetSubscriptionReport 订阅运营报表（管理面 `GET /subscription-reports`）。
//
// 窗口是**唯一**入口（本函数是 `from/to/max_days` 的唯一定义处）：缺省 clamp、
// 严格递增、跨度上限、超限类型化错误。业务口径全在 `buildSubscriptionReport`。
func (s *Service) GetSubscriptionReport(ctx context.Context, from, to *time.Time) (*SubscriptionReport, error) {
	now := s.statsClock().UTC()
	maxDays := s.subscriptionReportMaxDays()
	effFrom, effTo, err := subscriptionReportWindow(from, to, now, maxDays)
	if err != nil {
		return nil, err
	}
	facts, err := s.store.SubscriptionReportFacts(ctx, effFrom, effTo)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return buildSubscriptionReport(facts, effFrom, effTo, maxDays, now), nil
}

// subscriptionReportMaxDays 运行时窗口上限（`subscription.report_max_days`，缺省 365）。
//
// 脏值（<= 0）托底到注册表 Min=1：与 sweep 的动态间隔同款——注册表的 Min 只拦 HTTP
// 写入，库里若有更小的历史脏值，不能让报表永远 400。
//
// 上界夹到 `subscriptionReportMaxWindowDays`（36500 天）：`time.Duration` 在
// ~106752 天处回绕，脏值（例如 200000）会让窗口判定失真。夹在**读取之后、窗口判断
// 之前**，因此响应回显的 `window.max_days` 与 400 体里的 `max_days` 都是生效值
// （36500），前端据此收敛选择器。
func (s *Service) subscriptionReportMaxDays() int {
	days := s.settingIntOr(domain.SettingSubscriptionReportMaxDays, subscriptionReportFallbackMaxDays)
	if days < subscriptionReportMinMaxDays {
		days = subscriptionReportMinMaxDays
	}
	if days > subscriptionReportMaxWindowDays {
		days = subscriptionReportMaxWindowDays
	}
	// 到这里 days ∈ [1, 36500]：int 的宽度（哪怕 32 位）都装得下。
	return int(days)
}

// subscriptionReportWindow 报表窗口的**唯一**校验入口（spec §4.2 / §5）。
//
//   - `to` 缺省 = now；`from` 缺省 = `to − min(30d, maxDays)`（缺省请求绝不 400，
//     但缺省值同样被夹到上限内——照 K17）；
//   - `to` 必须**严格**晚于 `from`（相等也拒绝：空窗口没有口径意义）；
//   - 跨度上限 `maxDays × 24h`（UTC 无夏令时，`AddDate(0,0,-days)` 与 24h 等价）；
//     `maxDays` 已由 `subscriptionReportMaxDays` 夹到
//     `[subscriptionReportMinMaxDays, subscriptionReportMaxWindowDays]` ⇒ 这里的
//     `time.Duration` 乘法不存在回绕（int64 纳秒在 ~106752 天处溢出）；
//   - 超限 ⇒ `*ReportWindowError`（handler 手写 400 + `max_days`）。
func subscriptionReportWindow(from, to *time.Time, now time.Time, maxDays int) (time.Time, time.Time, error) {
	effTo := now
	if to != nil {
		effTo = to.UTC()
	}
	var effFrom time.Time
	if from != nil {
		effFrom = from.UTC()
	} else {
		days := subscriptionReportDefaultDays
		if days > maxDays {
			days = maxDays
		}
		effFrom = effTo.AddDate(0, 0, -days)
	}
	if !effTo.After(effFrom) {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"%w: subscription report window from must be strictly before to", ErrInvalidInput)
	}
	if effTo.Sub(effFrom) > time.Duration(maxDays)*24*time.Hour {
		return time.Time{}, time.Time{}, &ReportWindowError{MaxDays: maxDays}
	}
	return effFrom, effTo, nil
}

// buildSubscriptionReport 把七段事实折成响应（纯函数：无 DB、无时钟——`now` 由调用方传）。
func buildSubscriptionReport(facts *repository.SubscriptionReportFacts, from, to time.Time, maxDays int, now time.Time) *SubscriptionReport {
	out := &SubscriptionReport{
		Window:       SubscriptionReportWindow{From: from, To: to, MaxDays: maxDays},
		AsOf:         now,
		CashFlow:     subscriptionCashFlow(facts),
		MRR:          subscriptionMRR(facts),
		CreditUsage:  subscriptionCreditUsage(facts),
		CloseReasons: subscriptionCloseReasons(facts),
		Lifecycle:    subscriptionLifecycle(facts),
		Disclaimer:   append([]string(nil), subscriptionReportDisclaimer...),
	}
	out.PlanDistribution = make([]SubscriptionReportPlanShare, 0, len(facts.PlanDistribution))
	for _, row := range facts.PlanDistribution {
		out.PlanDistribution = append(out.PlanDistribution, SubscriptionReportPlanShare{
			PlanID:  row.PlanID,
			Name:    subscriptionPlanName(row.PlanID, row.Name),
			Cycles:  row.Cycles,
			Granted: row.Granted,
		})
	}
	return out
}

// subscriptionPlanName 套餐名的展示回填：软删/行缺失时显示 `#<id>`（不显示空串——
// 空串会让前端以为"没有套餐"，而实际是"套餐名读不到"）。
func subscriptionPlanName(planID int64, name string) string {
	if name != "" {
		return name
	}
	return fmt.Sprintf("#%d", planID)
}

// subscriptionCashFlow 现金流段：日桶 + 总额（总额 = 日桶之和，同源不重算）。
func subscriptionCashFlow(facts *repository.SubscriptionReportFacts) SubscriptionReportCashFlow {
	out := SubscriptionReportCashFlow{Buckets: make([]SubscriptionReportCashFlowBucket, 0, len(facts.CashFlow))}
	for _, row := range facts.CashFlow {
		out.Buckets = append(out.Buckets, SubscriptionReportCashFlowBucket{Date: row.Day, Amount: row.Amount})
		out.Total = saturatingAddInt64(out.Total, row.Amount)
	}
	return out
}

// subscriptionMRR MRR 段：逐 (套餐, 条款, 价) 分组算 `mrrX10000` 再按套餐聚合。
//
// 每行 = 该分组内的订阅数 × 单订阅 MRR（`active` 次重复）⇒ 一次乘法即可，不必展开
// 逐订阅。乘除全部走 `math/big.Int`（见文件头：price 上界 1e16，`×120000` 会溢出）。
func subscriptionMRR(facts *repository.SubscriptionReportFacts) SubscriptionReportMRR {
	perPlan := make(map[int64]*big.Int, 16)
	active := make(map[int64]int64, 16)
	total := new(big.Int)
	for _, row := range facts.MRR {
		// 零价套餐**保留**行：`mrr_usd: 0` 配上 `active` 是「免费套餐有 N 个在期
		// 订阅」这个事实，隐藏它等于把用户数从报表里抹掉（MRR 为 0 不等于没有订阅）。
		x := subscriptionMRRX10000(row.Price, row.PeriodKind, row.PeriodCount, row.Active)
		if perPlan[row.PlanID] == nil {
			perPlan[row.PlanID] = new(big.Int)
		}
		perPlan[row.PlanID].Add(perPlan[row.PlanID], x)
		active[row.PlanID] += row.Active
		total.Add(total, x)
	}
	ids := make([]int64, 0, len(perPlan))
	for id := range perPlan {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	names := make(map[int64]string, len(facts.MRR))
	for _, row := range facts.MRR {
		if _, seen := names[row.PlanID]; !seen {
			names[row.PlanID] = row.Name
		}
	}
	out := SubscriptionReportMRR{
		Total: subscriptionMRRUnits(total),
		Plans: make([]SubscriptionReportMRRPlan, 0, len(ids)),
	}
	for _, id := range ids {
		out.Plans = append(out.Plans, SubscriptionReportMRRPlan{
			PlanID: id,
			Name:   subscriptionPlanName(id, names[id]),
			MRR:    subscriptionMRRUnits(perPlan[id]),
			Active: active[id],
		})
	}
	return out
}

// subscriptionMRRX10000 一组订阅的 MRR×10⁴（量纲：price 的**单位** × 10⁴）。
//
// 公式逐字来自 spec §1.62：`months ⇒ price×120000/count`、`days ⇒ price×304375/count`，
// 四舍五入 `(a + count/2)/count`（整数除法的向下取整后再按余数进位——这里用
// `+count/2` 实现同一舍入规则）。`active` 是分组内的订阅数，最后乘上去。
func subscriptionMRRX10000(price int64, periodKind string, count int, active int64) *big.Int {
	if price <= 0 || count <= 0 || active <= 0 {
		return new(big.Int)
	}
	factor := subscriptionMRRDaysFactor
	if periodKind == domain.PeriodKindMonths {
		factor = subscriptionMRRMonthsFactor
	}
	n := new(big.Int).Mul(big.NewInt(price), big.NewInt(factor))
	n.Add(n, big.NewInt(int64(count)/2))
	n.Quo(n, big.NewInt(int64(count)))
	return n.Mul(n, big.NewInt(active))
}

// subscriptionMRRUnits MRR×10⁴ → **单位**（四舍五入），超 int64 时饱和。
//
// 饱和而不是回绕：报表里出现负的 MRR 会把"金额"读成"退款"，比一个明显过大的值
// 危险得多（饱和值在 UI 上是不可能出现的天量，一眼可知数据异常）。
func subscriptionMRRUnits(x *big.Int) int64 {
	if x.Sign() <= 0 {
		return 0
	}
	q := new(big.Int).Add(x, big.NewInt(subscriptionMRRScale/2))
	q.Quo(q, big.NewInt(subscriptionMRRScale))
	if !q.IsInt64() {
		return math.MaxInt64
	}
	return q.Int64()
}

// subscriptionCreditUsage 授信使用率段（推断口径）：
//
//	分母 = Σ granted_amount（已含 proration 折算）
//	分子 = max(Σ granted_amount − Σ unused_amount, 0)（收口快照；负数按 0 处理——
//	       unused > granted 只可能是数据异常，负的"已用"没有语义）
//	ratio_bp = 分母 > 0 ? 分子×10000/分母 : 0
//
// ⚠ 分子是**先累加两个总量再相减**，不是逐 plan 的 `granted−unused` 再相加：逐行
// 夹零会把某一行异常的负值丢掉，使总量与"Σ granted − Σ unused"这个口径不一致
// （逐 plan 列仍按行夹零，见下方 `plans`——两列口径不同是**有意的**：单元行夹零
// 保护单行读数，总量守恒保护卡片读数；差异只在数据异常时出现，已在 AGENTS.md 记录）。
func subscriptionCreditUsage(facts *repository.SubscriptionReportFacts) SubscriptionReportCreditUsage {
	out := SubscriptionReportCreditUsage{Plans: make([]SubscriptionReportCreditPlan, 0, len(facts.CreditUsage))}
	var totalUnused int64
	for _, row := range facts.CreditUsage {
		out.Granted = saturatingAddInt64(out.Granted, row.Granted)
		totalUnused = saturatingAddInt64(totalUnused, row.Unused)
		// 逐 plan 行的"已用"保留行级夹零（单行读数；unused > granted 是异常行，
		// 负金额没有语义）。总量在循环后按两个总和重算。
		used := subscriptionUsedAmount(row.Granted, row.Unused)
		out.Plans = append(out.Plans, SubscriptionReportCreditPlan{
			PlanID:  row.PlanID,
			Name:    subscriptionPlanName(row.PlanID, row.Name),
			Granted: row.Granted,
			Used:    used,
			RatioBP: subscriptionRatioBP(used, row.Granted),
		})
	}
	out.Used = subscriptionUsedAmount(out.Granted, totalUnused)
	out.RatioBP = subscriptionRatioBP(out.Used, out.Granted)
	return out
}

// subscriptionUsedAmount 已用量 = `max(granted − unused, 0)`（负金额没有语义）。
//
// 两个入参都是非负的聚合量 ⇒ `unused >= granted` 时返回 0，否则差值为正、不会溢出
// int64（两侧都在 int64 上界之内，差值只会更小）。
func subscriptionUsedAmount(granted, unused int64) int64 {
	if unused >= granted {
		return 0
	}
	return granted - unused
}

// subscriptionCloseReasons 收口原因段：三个原因固定存在（缺数据 = 零值）。
//
// 只取 `expire`/`revoke`/`upgrade` 三个已知原因；未来新增原因**不进**本契约面
// （那是一次 contract 变更，不是"顺手多一个键"）。
func subscriptionCloseReasons(facts *repository.SubscriptionReportFacts) SubscriptionReportCloseReasons {
	var out SubscriptionReportCloseReasons
	for _, row := range facts.CloseReasons {
		switch domain.SubscriptionCloseReason(row.Reason) {
		case domain.SubscriptionCloseReasonExpire:
			out.Expire.Unused = row.Unused
		case domain.SubscriptionCloseReasonRevoke:
			out.Revoke.Unused = row.Unused
		case domain.SubscriptionCloseReasonUpgrade:
			out.Upgrade = SubscriptionReportUpgradeGroup{
				Unused:         row.Unused,
				CreditDiscount: row.CreditDiscount,
				Charged:        row.Charged,
				Granted:        row.Granted,
			}
		}
	}
	return out
}

// subscriptionLifecycle 活跃/终止段：当前计数 + 终止数/期初分母（近似）。
//
// `terminated` 与 `opening_base` 由 repo 的一条语句给出（见
// `subscriptionReportLifecycleSQL`）；`approximate` 恒 true——这两项**不是**账本事实，
// 而是"按当前派生状态与周期行重建"的近似值。
func subscriptionLifecycle(facts *repository.SubscriptionReportFacts) SubscriptionReportLifecycle {
	out := SubscriptionReportLifecycle{
		Terminated:  facts.Terminated,
		OpeningBase: facts.OpeningBase,
		Approximate: true,
	}
	for _, row := range facts.StatusCounts {
		switch domain.SubscriptionStatus(row.Status) {
		case domain.SubscriptionStatusActive:
			out.Active = row.Count
		case domain.SubscriptionStatusGrace:
			out.Grace = row.Count
		case domain.SubscriptionStatusPending:
			out.Pending = row.Count
		case domain.SubscriptionStatusCanceled:
			out.Canceled = row.Count
		}
	}
	out.ChurnBP = subscriptionRatioBP(out.Terminated, out.OpeningBase)
	return out
}

// subscriptionRatioBP 万分数：`num×10000/den`（分母 <= 0 ⇒ 0）。
//
// 乘法走 big.Int：`granted` 这类累加量可达 1e16 以上，`×10000` 会溢出 int64。
// 非 int64 结果只可能出现在数据异常时，饱和到 MaxInt32（int 的平台无关上界）。
func subscriptionRatioBP(num, den int64) int {
	if num <= 0 || den <= 0 {
		return 0
	}
	q := new(big.Int).Mul(big.NewInt(num), big.NewInt(10000))
	q.Quo(q, big.NewInt(den))
	if !q.IsInt64() || q.Int64() > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(q.Int64())
}

// saturatingAddInt64 饱和加法（报表聚合量）：正溢出夹到 MaxInt64。
//
// 为什么不用回绕：金额回绕会变成负数，前端把负金额读成"退款"——静默错账。
func saturatingAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}
