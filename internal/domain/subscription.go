// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 订阅制（设计 `subscription-plans` v11 §6.1/§7.1/§7.2/§7.3）：**词表 + 纯函数**。
//
// 本文件是订阅周期数学、首期/升级折算、派生状态的**唯一实现**。纪律（与 `probe.go` /
// `request_patch_headers.go` 同一条）：
//
//   - **无 IO、无全局状态、无时钟**：`now` 与容差（`tolerance`）一律由调用方传入。
//     不 import config / repository / service / logx，不读进程时区。
//   - **无浮点**：bp 与金额全部整数运算（`ProrationBP` 的四舍五入走 128 位中间量，
//     见该函数注释）。
//   - 调用方（D2 的 service/repository）不得复制这里的算法——周期网格与折算只有这一份。
//   - 数据库侧（迁移 0023）对同一批词表另有值域 CHECK 作兜底：`period_kind`、
//     `subscriptions.status`、`subscriptions.source`、`subscription_cycles.change_kind`、
//     `subscription_cycles.close_reason`。两边必须同步（改词表 = 改迁移 + 本文件）。
//
// 时区纪律（设计 §7.2 F7）：锚点的「墙钟」解释在 `server.time_zone`（`config.Server.TimeZone`，
// nil = UTC）。`AdvanceBoundary` 在该 `*time.Location` 里做 `time.Date(...)`，返回**UTC**
// 时刻；落库前一律 `.UTC()`，所有比较都在绝对时刻上做（`pgx` 扫 `timestamptz` 默认落
// `time.Local`，直接拿扫描值与墙钟比较会让「每月 1 日 07:00」漂成 15:00Z）。

import (
	"errors"
	"fmt"
	"math/bits"
	"time"
)

// PeriodKind 词表（设计 §6.1）：`period_kind` 的取值只有这两个，DB 侧有值域 CHECK 兜底。
const (
	// PeriodKindDays 按天推进（1..365 天）。
	PeriodKindDays = "days"
	// PeriodKindMonths 按月推进（1..36 月，月末按 `anchor_day` 钳制）。
	PeriodKindMonths = "months"
)

// ValidPeriodKind 报告 kind 是否属于周期词表。写面校验与 `AdvanceBoundary` 共用它
// （单一口径，避免「校验放过一个 kind、推进函数不认」的分叉）。
func ValidPeriodKind(kind string) bool {
	return kind == PeriodKindDays || kind == PeriodKindMonths
}

// SubscriptionStatus 订阅状态（设计 §7.1）。它是**派生载体**：真值是
// `(started_at, period_end, auto_renew, grace_days, canceled_at)`，唯一写点是 sweep 的
// `recomputeStatus`；别处不得手写 'active'（对照 `rm.payerID` 单写点的纪律）。
type SubscriptionStatus string

const (
	// SubscriptionStatusPending 已建单、锚点未到（管理员可把 `started_at` 排到未来）：
	// 不发放、不授予权益。
	SubscriptionStatusPending SubscriptionStatus = "pending"
	// SubscriptionStatusActive 在期内。
	SubscriptionStatusActive SubscriptionStatus = "active"
	// SubscriptionStatusGrace 自动续费仍在尝试的窗口：**只保留权益**（组/并发），
	// 不新发授信、不延长授信寿命（授信在 `period_end` 就过期）。
	SubscriptionStatusGrace SubscriptionStatus = "grace"
	// SubscriptionStatusExpired 终态（期末未续/宽限用尽）。
	SubscriptionStatusExpired SubscriptionStatus = "expired"
	// SubscriptionStatusCanceled 终态（管理员吊销/立即终止）。用户「不再续订」是
	// `auto_renew=false`，**不是** canceled。
	SubscriptionStatusCanceled SubscriptionStatus = "canceled"
)

// SubscriptionSource 订阅来源（设计 §6.1）：`purchase` 走付款履约，`admin` 由管理员
// 发放且到期**免单续发**（§7.5 D7/F4）。是否收费由本列决定，`auto_renew` 只管「续不续」。
type SubscriptionSource string

const (
	SubscriptionSourcePurchase SubscriptionSource = "purchase"
	SubscriptionSourceAdmin    SubscriptionSource = "admin"
)

// SubscriptionCloseReason 周期收口原因（设计 §7.3）：`closeCycle` 只写一次，唯一记法
// 是 `(settled_at, close_reason)` 同生同灭（DB 上有配对 CHECK）。
type SubscriptionCloseReason string

const (
	// SubscriptionCloseReasonExpire 自然到期（下一周期发放前 / sweep 判定到期）。
	SubscriptionCloseReasonExpire SubscriptionCloseReason = "expire"
	// SubscriptionCloseReasonRevoke 吊销/立即终止（权益立即终止，不追缴已用）。
	SubscriptionCloseReasonRevoke SubscriptionCloseReason = "revoke"
	// SubscriptionCloseReasonUpgrade 周期内升级结算。
	SubscriptionCloseReasonUpgrade SubscriptionCloseReason = "upgrade"
)

// SubscriptionChangeKind 周期行的「形态」标记（设计 §6.1）：NULL = 整周期正常发放。
type SubscriptionChangeKind string

const (
	// SubscriptionChangeInitialPartial 首期不满整周期（按 bp 折算）。
	SubscriptionChangeInitialPartial SubscriptionChangeKind = "initial_partial"
	// SubscriptionChangeUpgrade 周期内升级产生的段（`segment >= 1`）。
	SubscriptionChangeUpgrade SubscriptionChangeKind = "upgrade"
)

// 订阅制运行时设置键（`DefaultSettings` 里的 4 条；D2/D3 的消费方引用这些常量）。
//
// 它们不是 config.toml 键：值由管理面 PUT 落库、读路径从设置快照取（与 `mail.*` /
// `payment.*` 同一机制）。越界由 `service.UpdateSetting` 从注册表的 Min/Max 派生 400。
const (
	// SettingSubscriptionEnabled 订阅制总开关（默认 false = 现状行为不变）。
	SettingSubscriptionEnabled = "subscription.enabled"
	// SettingSubscriptionSweepIntervalSeconds sweep 周期（秒，Min 10）：自动续费/宽限/
	// 到期的判定粒度，也是首期折算容差的半个来源（容差 = 2 × 本值）。
	SettingSubscriptionSweepIntervalSeconds = "subscription.sweep_interval_seconds"
	// SettingSubscriptionEventsRetentionDays `subscription_events` 保留天数（Min 30）。
	SettingSubscriptionEventsRetentionDays = "subscription.events_retention_days"
	// SettingSubscriptionReportMaxDays 订阅报表窗口上限（天，Min 1）。
	SettingSubscriptionReportMaxDays = "subscription.report_max_days"
)

// ErrSubscriptionBoundary 是 `AdvanceBoundary` 的参数错误（非 panic、非静默）。
var ErrSubscriptionBoundary = errors.New("domain: subscription: invalid boundary argument")

// AdvanceBoundary 推进一个周期边界（设计 §7.2 的锚点网格）：返回 `from` 之后第 `count`
// 个周期的边界**UTC 时刻**。
//
//   - `loc == nil` 按 UTC；`from` 先转 `loc` 取墙钟（时:分:秒:纳秒沿用 `from`）。
//   - `days`：在 `loc` 里 `time.Date(y, m, d+count, 墙钟…)`，跨月/年由 `time.Date` 归一化。
//   - `months`：先把 `(y, m)` 归一化到 `m+count`，取该月天数，`d := min(anchorDay, daysIn)`，
//     再 `time.Date(y, m, d, 墙钟…)`——**每次**都用 `anchorDay` 钳制（1/31 → 2/28 → 3/31，
//     不会退化成 3/28）。
//
// 三条不变量（设计 §7.2）：
//
//	① 锚点不漂：`anchorDay` 与墙钟恒等于 `started_at` 的 day/时刻，永不改写；本函数
//	   每次都从入参重算，不做增量累加。
//	② 月末钳制用**归一化后**的 `(y,m)` 算天数（先钳制再进 `time.Date`，否则
//	   `time.Date(2026, 2, 31, …)` 会溢出成 3/3）。
//	③ `count > 0` 时结果严格晚于 `from`（`days` 至少 24h−2h，`months` 至少 28 天）。
//
// 错误面：`count <= 0`、未知 `kind`、`anchorDay ∉ [1,31]` 一律返回 error（不 panic、
// 不静默当成 1 个月）。
func AdvanceBoundary(from time.Time, kind string, count, anchorDay int, loc *time.Location) (time.Time, error) {
	if !ValidPeriodKind(kind) {
		return time.Time{}, fmt.Errorf("%w: unknown period kind %q", ErrSubscriptionBoundary, kind)
	}
	if count <= 0 {
		return time.Time{}, fmt.Errorf("%w: period count must be positive, got %d", ErrSubscriptionBoundary, count)
	}
	if anchorDay < 1 || anchorDay > 31 {
		return time.Time{}, fmt.Errorf("%w: anchor day out of range 1..31, got %d", ErrSubscriptionBoundary, anchorDay)
	}
	if loc == nil {
		loc = time.UTC
	}
	// wallClock 在 loc 里构造 (y, m, d) 这一天、时刻沿用 from 在该 loc 的墙钟。
	// 用 loc 构造而不是手工加减小时：DST 偏移变化时墙钟时刻保持不变（设计 F7）。
	local := from.In(loc)
	wallClock := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day,
			local.Hour(), local.Minute(), local.Second(), local.Nanosecond(), loc)
	}

	var out time.Time
	switch kind {
	case PeriodKindDays:
		out = wallClock(local.Year(), local.Month(), local.Day()+count)
	case PeriodKindMonths:
		// 先归一化 (year, month+count)：避免逐月循环，也避免「先加月再钳制」的顺序错误。
		totalMonths := local.Year()*12 + int(local.Month()) - 1 + count
		year, month := totalMonths/12, time.Month(totalMonths%12+1)
		day := anchorDay
		if days := daysInMonth(year, month); day > days {
			day = days
		}
		out = wallClock(year, month, day)
	}
	return out.UTC(), nil
}

// daysInMonth 返回 year 年 month 月的天数（month 必须是 1..12）。
// 用「下个月 0 日」的归一化取值，避免手写闰年表。
func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// ProrationBP 是「本期实际时长 / 名义周期时长」的万分数（设计 §7.2 F2；10000 = 整周期）。
//
// 判定顺序是**契约**（r1 修正：先判过期，容差不能吞掉「整周期已过」）：
//
//	① boundaryEnd <= boundaryStart        ⇒ 0（退化区间，不补发）
//	② now >= boundaryEnd                  ⇒ 0（整周期已过 ⇒ 绝不签发已过期授信）
//	③ now <= boundaryStart                ⇒ 10000（没迟到）
//	④ now <= boundaryStart + tolerance    ⇒ 10000（容差条款：正常续发恒走这条，
//	                                        否则每个 tick 的几十毫秒误差会让每期都少发一点）
//	⑤ 否则 round(10000 × (boundaryEnd − now) / (boundaryEnd − boundaryStart))，钳到 [0,10000]
//
// 为什么 ② 必须前移到 ④ 之前：`subscription.sweep_interval_seconds` **没有上限**，容差
// 可能 ≥ 周期；若先判容差，一个停摆很久的 sweep 醒来会把「整周期已过」判成整周期发放。
//
// `tolerance` 由调用方给（= 2 × `subscription.sweep_interval_seconds`）；本函数不读配置。
func ProrationBP(boundaryStart, boundaryEnd, now time.Time, tolerance time.Duration) int {
	period := boundaryEnd.Sub(boundaryStart)
	if period <= 0 {
		return 0
	}
	if !now.Before(boundaryEnd) {
		return 0
	}
	if !now.After(boundaryStart) {
		return 10000
	}
	if tolerance > 0 && !now.After(boundaryStart.Add(tolerance)) {
		return 10000
	}
	return int(ratioBP(boundaryEnd.Sub(now), period))
}

// ratioBP 返回 round(10000 × numerator / denominator)，要求
// `0 <= numerator < denominator`（调用方已钳好）⇒ 结果恒在 [0,10000]。
//
// 为什么不用 `(num*10000 + den/2) / den` 直接乘：`time.Duration` 是纳秒，1 个月 ≈ 2.7e15 ns，
// 乘 10000 就溢出 int64（安全上限只有 ~10.6 天——比任何真实计费周期都短）。这里用
// 128 位中间量做**精确**整数四舍五入（`math/bits`，无浮点）。
func ratioBP(numerator, denominator time.Duration) int64 {
	const scale = 10000
	if numerator <= 0 || denominator <= 0 || numerator >= denominator {
		// 调用方保证 0 < numerator < denominator；这里是防御分支（不静默返回错误值之外的东西）。
		if numerator <= 0 {
			return 0
		}
		return scale
	}
	hi, lo := bits.Mul64(uint64(numerator), scale)
	lo, carry := bits.Add64(lo, uint64(denominator)/2, 0)
	hi += carry
	// numerator < denominator ⇒ 商 < scale ≤ 10000 ⇒ 不会触发 Div64 的溢出 panic。
	quotient, _ := bits.Div64(hi, lo, uint64(denominator))
	return int64(quotient)
}

// GrantedUnits 返回本周期实际发放的授信额度：`⌊allowance × bp / 10000⌋`（设计 §7.2/§7.3）。
//
// 防溢出：直接算 `allowance × bp` 在 allowance 接近 `math.MaxInt64` 时会溢出；这里拆成
// `q = allowance/10000`、`r = allowance%10000`，两项乘积都远小于 int64 上限。
// `bp` 越界（>10000）按 10000 截断，保证「发放 ≤ 额度」在任何输入下都成立。
func GrantedUnits(allowance int64, bp int) int64 {
	if allowance <= 0 || bp <= 0 {
		return 0
	}
	if bp > 10000 {
		bp = 10000
	}
	q := allowance / 10000
	r := allowance % 10000
	return q*int64(bp) + r*int64(bp)/10000
}

// ShouldSkipCycle 报告这一期是否**不建周期行**（设计 §7.2 第 3 条）：
// `bp < 100`（不到 1% 周期，浪费的行）或（`allowance > 0` 且折算后为 0）。
//
// `allowance == 0`（纯权益套餐）**不**跳过：那是唯一有意义的 0 额行，权益（组/并发）
// 仍要靠它挂载。跳过时调用方写一条 `cycle_skipped` 事件（而不是静默丢弃）。
func ShouldSkipCycle(bp int, allowance int64) bool {
	if bp < 100 {
		return true
	}
	return allowance > 0 && GrantedUnits(allowance, bp) == 0
}

// EffectiveEnd 返回「权益结束时刻」：`autoRenew` 关掉时就是 `periodEnd`（用户「不再续订」
// **不白拿** `grace_days`）；开启时是 `periodEnd + graceDays × 24h`。
//
// 宽限用**绝对** 24 小时（设计 §7.1「单位为秒，UTC」），不是日历日——它是「自动续费还在
// 尝试」的窗口，跨 DST 的墙钟差异与语义无关。
func EffectiveEnd(periodEnd time.Time, autoRenew bool, graceDays int) time.Time {
	if !autoRenew || graceDays <= 0 {
		return periodEnd
	}
	return periodEnd.Add(time.Duration(graceDays) * 24 * time.Hour)
}

// SubscriptionStatusOf 由真值五元组派生状态（设计 §7.1 逐字）：
//
//	canceledAt != nil                     ⇒ canceled（优先于一切）
//	now < startedAt                       ⇒ pending（管理员排期未开始：不发放、不授予权益）
//	now < periodEnd                       ⇒ active
//	autoRenew && now < effectiveEnd       ⇒ grace
//	否则                                   ⇒ expired
//
// 注意 `now == periodEnd` 不是 active（区间是 `[period_start, period_end)`）：期末那一瞬
// 就进入 grace/expired；`now == effectiveEnd` 同理是 expired。
func SubscriptionStatusOf(startedAt, periodEnd time.Time, autoRenew bool, graceDays int, canceledAt *time.Time, now time.Time) SubscriptionStatus {
	if canceledAt != nil {
		return SubscriptionStatusCanceled
	}
	if now.Before(startedAt) {
		return SubscriptionStatusPending
	}
	if now.Before(periodEnd) {
		return SubscriptionStatusActive
	}
	if now.Before(EffectiveEnd(periodEnd, autoRenew, graceDays)) {
		return SubscriptionStatusGrace
	}
	return SubscriptionStatusExpired
}
