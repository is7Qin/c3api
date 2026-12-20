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
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	return int(ratioBP(boundaryEnd.Sub(now), period, ratioRoundHalf))
}

// ratioBP 是 128 位万分数内核：返回 10000 × numerator / denominator，按 mode 舍入。
//
// 要求 `0 <= numerator < denominator`（调用方已钳好）⇒ 结果恒在 [0,10000]。
//
// 为什么不用 `(num*10000 + den/2) / den` 直接乘：`time.Duration` 是纳秒，1 个月 ≈ 2.7e15 ns，
// 乘 10000 就溢出 int64（安全上限只有 ~10.6 天——比任何真实计费周期都短）。这里用
// 128 位中间量做**精确**整数运算（`math/bits`，无浮点）。
//
// **单一内核**：`ProrationBP`（round）与 `RemainingRatioBP`（floor）共用本函数——舍入
// 模式是参数而不是第二份实现（spec §1「service 禁止复制 128 位实现」）。两个出口的差别
// 只在是否加 `denominator/2`：一份乘除、一个 if，不存在第二套溢出分析。
func ratioBP(numerator, denominator time.Duration, mode ratioRoundMode) int64 {
	const scale = 10000
	if numerator <= 0 || denominator <= 0 || numerator >= denominator {
		// 调用方保证 0 < numerator < denominator；这里是防御分支（不静默返回错误值之外的东西）。
		if numerator <= 0 {
			return 0
		}
		return scale
	}
	hi, lo := bits.Mul64(uint64(numerator), scale)
	switch mode {
	case ratioRoundFloor:
		// 向下取整：不加半个分母。
	default: // ratioRoundHalf
		var carry uint64
		lo, carry = bits.Add64(lo, uint64(denominator)/2, 0)
		hi += carry
	}
	// numerator < denominator ⇒ 商 < scale ≤ 10000 ⇒ 不会触发 Div64 的溢出 panic。
	quotient, _ := bits.Div64(hi, lo, uint64(denominator))
	return int64(quotient)
}

// ratioRoundMode 是 ratioBP 的舍入模式。两个取值各有唯一消费者：
//   - `ratioRoundHalf`：`ProrationBP`（首期/迟到折算，设计 §7.2 F2 的「四舍五入」）；
//   - `ratioRoundFloor`：`RemainingRatioBP`（升级剩余比例，设计 §7.5 的 `⌊10000×r⌋`）。
//
// 新加第三种舍入（如 ceil）必须先问「是不是真的需要第二个内核出口」——这里的
// 存在意义就是**不**出现第二份 128 位乘除。
type ratioRoundMode int

const (
	ratioRoundHalf ratioRoundMode = iota
	ratioRoundFloor
)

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

// EffectiveSubscriptionStatus 是**权益口径**的状态判据（spec subscription-entitlement
// §1.1 / E1-1）：`(status, source, 真值五元组, now)` → 此刻的**有效**状态。
//
// 唯一例外是 `source='purchase' AND status='pending'`：那一类是「**待支付**」，由订单
// 驱动（`checkout` 建行时 `status` 就是 `pending`），**不能**按 `started_at` 派生——否则
// 未付款行会在 `started_at <= now` 时被算成 `active`，权益白给、支付履约还会撞上
// 「已 active ⇒ alreadyPaid」。这类行原样返回存储状态（`pending`）。
//
// 其它行一律按 `SubscriptionStatusOf` 的真值五元组派生：**存储列可能滞后于真值**
// （`status` 的唯一落库写点是 sweep 的 `recomputeStatusTx`；E1 不跑 sweep），所以
// 「订阅此刻还算不算数」必须用本判据，**不能**直接读 `status` 列。
//
// 消费方三处、判据只有这一份（复制四分支 = 造出第二份真值）：
//   - `repository.KeyRepo.LoadKeys` 的装载期折叠（组资格 + 并发 floor）；
//   - `service.grantingSubscription`（组资格判据 `groupEntitled` 与用户可见组列表
//     `ListGroupsForUser` 的共读点，写路径快照与装载期因此同源）；
//   - `service.recomputeStatusTx`（状态落库前的派生，本身即唯一写点）。
//
// 本函数只回答「此刻是什么状态」；「什么状态算授予」是另一个判据，唯一实现在
// `SubscriptionGrantsEntitlement`（设计 §7.1：grace **只保留权益**，不新发授信；
// `pending`（待支付/排期未到）/ `expired` / `canceled` 一律不授予）。
func EffectiveSubscriptionStatus(status SubscriptionStatus, source SubscriptionSource,
	startedAt, periodEnd time.Time, autoRenew bool, graceDays int,
	canceledAt *time.Time, now time.Time) SubscriptionStatus {
	if source == SubscriptionSourcePurchase && status == SubscriptionStatusPending {
		return status
	}
	return SubscriptionStatusOf(startedAt, periodEnd, autoRenew, graceDays, canceledAt, now)
}

// SubscriptionGrantsEntitlement 报告某个**有效状态**是否处于授予面（spec
// subscription-entitlement §4.1/§5）：只有 `active` 与 `grace` 授予组资格与并发
// floor；`pending`（待支付/排期未到）/ `expired` / `canceled` 一律不授予。
//
// 入参必须是 `EffectiveSubscriptionStatus` 的返回值（存储 `status` 列会滞后于真值，
// 直接拿列值调本函数等于绕过派生口径）。
//
// 判据只有这一份：装载期折叠（`repository.KeyRepo.LoadKeys`）、写路径快照
// （`service.groupEntitled`）、用户可见组列表（`service.ListGroupsForUser`）都调它。
// 各自复写 `st == active || st == grace` 会造出第二份真值——改门必须一处生效、处处
// 生效（`TestSubscriptionGrantsEntitlement` 逐格钉住五态）。
func SubscriptionGrantsEntitlement(st SubscriptionStatus) bool {
	return st == SubscriptionStatusActive || st == SubscriptionStatusGrace
}

// RemainingRatioBP 是「本期剩余比例」的万分数（设计 §7.5 升级折算；spec D2a §1 钉死口径）：
//
//	now <= periodStart            ⇒ 10000（整周期剩余）
//	now >= periodEnd              ⇒ 0（已过期，调用方在此之前就会 409）
//	否则                           ⇒ ⌊10000 × (periodEnd−now) / (periodEnd−periodStart)⌋
//
// **分母是 `subscriptions.period_start/period_end`（B_n/B_{n+1} 名义口径）**，不是周期行的
// `period_start`（迟到首期的周期行起点是付款时刻 `max(B_n,now)`）——升级的「剩余时段」按
// 名义网格算，与存储的 `proration_bp` 自洽。舍入是 **floor**（`ratioRoundFloor`）：应收的
// 精确值另由 `CeilUnitsByRatio` 算，bp 只用于应发与审计。
func RemainingRatioBP(periodStart, periodEnd, now time.Time) int {
	period := periodEnd.Sub(periodStart)
	if period <= 0 {
		return 0
	}
	if !now.After(periodStart) {
		return 10000
	}
	if !now.Before(periodEnd) {
		return 0
	}
	return int(ratioBP(periodEnd.Sub(now), period, ratioRoundFloor))
}

// CeilUnitsByRatio 返回 ⌈units × num / den⌉（升级应收的**精确**上取整，设计 §7.5）。
//
// 为什么不用 bp：应收必须 ≥ 按剩余时段算的真值（少收会形成负折抵/白送），而 bp 是
// floor 的万分数 ⇒ 按 bp 算会少收（spec §1 明确要求精确 ceil）。128 位乘除，无浮点。
//
// 边界：`units <= 0 || num <= 0 || den <= 0` ⇒ 0；`num >= den` ⇒ units（比例 ≥1 不放大）。
// `units * num` 在 `units` 接近 MaxInt64 时溢出 int64 ⇒ 用 bits.Mul64/Div64。
func CeilUnitsByRatio(units int64, num, den int64) int64 {
	if units <= 0 || num <= 0 || den <= 0 {
		return 0
	}
	if num >= den {
		return units
	}
	hi, lo := bits.Mul64(uint64(units), uint64(num))
	var carry uint64
	lo, carry = bits.Add64(lo, uint64(den)-1, 0)
	hi += carry
	// num < den ⇒ ⌈units×num/den⌉ ≤ units ≤ MaxInt64 ⇒ hi < den 恒成立；
	// 这个分支是防御（Div64 在 hi >= den 时 panic，而不是返回错误）。
	if hi >= uint64(den) {
		return math.MaxInt64
	}
	q, _ := bits.Div64(hi, lo, uint64(den))
	if q > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(q)
}

// SubscriptionActorKind 事件的操作者类型（设计 §6.1 的 `actor_kind`，DB 有值域 CHECK）。
type SubscriptionActorKind string

const (
	// SubscriptionActorUser 用户自助动作（checkout / 自动续费开关）。
	SubscriptionActorUser SubscriptionActorKind = "user"
	// SubscriptionActorAdmin 管理面动作（开通 / 改条款 / 改本期 / 吊销 / 补发）。
	SubscriptionActorAdmin SubscriptionActorKind = "admin"
	// SubscriptionActorWorker 后台 worker（D2a 不写，E 的 sweep 用）。
	SubscriptionActorWorker SubscriptionActorKind = "worker"
)

// subscription_events.action 词表（设计 §6.1：DB 只兜形状 `^[a-z_]{1,24}$`，词表在 Go）。
//
// **长度 ≤24 是硬约束**（0023 的 `subscription_events_action_shape` CHECK）：名字超长在
// DB 层是 23514，不是编译错。本包的 `TestSubscriptionEventActionVocabulary` 逐条钉住长度与
// 形状，加新动作必须先过那条用例。
const (
	// SubscriptionEventLatePaymentManual 已收款但无法安全发放（付款拖过整期 / 跨整期 /
	// 终态迟到付款 / 其他 skipped）⇒ 置 paid + 人工处置（spec §1 履约 ②③′④）。
	SubscriptionEventLatePaymentManual = "late_payment_manual"
	// SubscriptionEventEarlyPayment 提前付款（回调早于 `period_end`）：只置 paid，
	// 发放交给边界 sweep（设计 §9）。
	SubscriptionEventEarlyPayment = "early_payment"
	// SubscriptionEventDoublePay 同槽重复付款（该槽已有周期行）：不二次发放。
	SubscriptionEventDoublePay = "double_pay"
	// SubscriptionEventCheckoutAbandoned 弃单清理：陈旧 purchase-pending 行被置 canceled。
	SubscriptionEventCheckoutAbandoned = "checkout_abandoned"
	// SubscriptionEventCheckoutPayURLFailed 签支付 URL 失败 ⇒ 关单 + pending 行 canceled。
	SubscriptionEventCheckoutPayURLFailed = "checkout_payurl_failed"
	// SubscriptionEventAdminGrantNoOrder 管理员免单开通（`source='admin'`、无订单）。
	SubscriptionEventAdminGrantNoOrder = "admin_grant_no_order"
	// SubscriptionEventCycleOverride 管理员改**本期**额度（`detail.scope='cycle'`）或
	// 升级折算（`detail.scope='upgrade'`）——两者都是"周期行被覆盖"的语义。
	SubscriptionEventCycleOverride = "cycle_override"
	// SubscriptionEventTermsOverride 管理员改**条款**（影响后续每期，不改当前周期/授信；
	// 设计 §7.5 的上半句）。与 `cycle_override` 分开是因为报表要能区分
	// 「改了这一期」与「改了以后每期」——共用一个词会把两类事混成一条时间线。
	SubscriptionEventTermsOverride = "terms_override"
	// SubscriptionEventCycleSkipped 该槽不建周期行（`B_{n+1} <= now` / `bp < 100` /
	// 折算后 0）。
	SubscriptionEventCycleSkipped = "cycle_skipped"
	// SubscriptionEventAutoRenewOn 打开自动续费。
	SubscriptionEventAutoRenewOn = "auto_renew_on"
	// SubscriptionEventAutoRenewOff 关掉自动续费（用户「不再续订」，不是吊销）。
	SubscriptionEventAutoRenewOff = "auto_renew_off"
	// SubscriptionEventPaymentUnfulfilled 采购首单付款拖过整期：订阅行置 canceled，
	// 钱已到账但无授信可发（管理员补开/退款）。
	SubscriptionEventPaymentUnfulfilled = "payment_unfulfilled"
	// SubscriptionEventRevoked 管理员吊销 / 立即终止（`closeCycle(revoke)` 的审计行）。
	// 设计 §6.1 的「吊销」事件位；spec §12 的长度清单没列它，但词表必须能表达这个
	// 状态迁移（否则吊销只能借 `late_payment_manual` 之名，报表会把两类事混在一起）。
	SubscriptionEventRevoked = "subscription_revoked"

	// --- 切片 E2（sweep worker）新增的四个动作位 ---
	//
	// 这四个动作由**后台 worker** 写（`actor_kind='worker'`），D2a/D2b 的 HTTP 面不会
	// 产生它们。它们与既有词表分开命名，是因为报表要能把「谁推进了生命周期」讲清楚：
	// `admin_grant_no_order` 是管理员建行、`scheduled_activated` 是**排期到点后的首次
	// 发放**、`renewed` 是**一次成功的续发**——三者在时间线上是不同事件（spec
	// subscription-sweep §1.4/§1.5 逐条点名）。
	//
	// SubscriptionEventScheduledActivated 排期到点/已付首单的**首次发放**（动作 A）：
	// 管理员排期行到点、或采购行的已付首单被补发。detail 带 `source`/`charged_units`。
	SubscriptionEventScheduledActivated = "scheduled_activated"
	// SubscriptionEventRenewed 自动续费**成功**（动作 B）：新周期已发放。detail 带
	// `source`（`admin` 免单 / `balance` 余额扣款 / `paid_order` 补发已付单）与实收。
	SubscriptionEventRenewed = "renewed"
	// SubscriptionEventRenewalFailed 自动续费**扣款失败**（动作 B）：订单留 pending，
	// 订阅按宽限规则落 `grace`/`expired`。**只在新建 pending 单时写一次**——否则宽限期
	// 每 tick 都会写一条，事件表被放大成噪音。
	SubscriptionEventRenewalFailed = "renewal_failed"
	// SubscriptionEventExpired 终态收口（动作 C，以及动作 A 的首期滞后与动作 B 的
	// 整周期滞后 / 余额不足 / 折算为 0 四条终止路径）。detail 带 `reason`，取值是
	// **封闭词表**（改词表 = 改报表口径）：
	//
	//	period_end           到期（auto_renew=false 或宽限用尽，由动作 C 写；行落 `expired`）
	//	grace_exhausted      宽限用尽（`auto_renew && grace_days>0`，由动作 C 写；行落 `expired`）
	//	activation_lag       动作 A：首期整期已过，不发放 ⇒ **终止**（只写一次）
	//	renewal_lag          动作 B：下一整周期已过，续费不再有意义 ⇒ **终止**
	//	insufficient_balance 动作 B：余额不足 ⇒ 派生落 expired，只写一次
	//	proration_zero       折算不足/为 0（`ShouldSkipCycle`）⇒ 不扣款不发放并**终止**：
	//	                     动作 B 的折算预判、以及 A/B 的发放命中 `IssueOutcomeSkipped`
	//	                     （已付单 / admin 免单）都写它——后者是整支评审 L9-1 的收口，
	//	                     不终止会让同一行每个 tick 重写一遍 `cycle_skipped`。
	//
	// **`activation_lag` / `renewal_lag` / `proration_zero` 三条「发不出授信 ⇒ 终止」的
	// 事件，落库时行是 `canceled` + `canceled_at`**：终止走 `SetCanceledAt`（`canceled_at`
	// + `status='canceled'` 成对写），因为 `status` 单落 `expired` 时真值五元组在宽限窗口
	// 内仍派生出 `grace` ⇒ 权益（组资格/并发 floor）没回收，且付款回调的
	// `recomputeStatusTx` 会把 grace 写回 `status` 让行重回 sweep 候选（服务侧见
	// `service.terminateSkippedSlotTx`）。动作 C 的 `period_end` / `grace_exhausted` 是
	// **自然到期**，行仍落 `expired`（宽限窗口内 C 不跑 ⇒ 没有权益残留窗口）。
	// **事件词表表达「这条订阅到此为止」，状态列表达「权益此刻是否算数」**——两者不要求
	// 同名，不要为对齐而改词表（改词表 = 改报表口径）。
	SubscriptionEventExpired = "expired"
)

// SubscriptionEventActions 是 action 词表的全量（审计/门禁用例逐条校验形状与长度）。
func SubscriptionEventActions() []string {
	return []string{
		SubscriptionEventLatePaymentManual, SubscriptionEventEarlyPayment,
		SubscriptionEventDoublePay, SubscriptionEventCheckoutAbandoned,
		SubscriptionEventCheckoutPayURLFailed, SubscriptionEventAdminGrantNoOrder,
		SubscriptionEventCycleOverride, SubscriptionEventTermsOverride,
		SubscriptionEventCycleSkipped, SubscriptionEventAutoRenewOn,
		SubscriptionEventAutoRenewOff, SubscriptionEventPaymentUnfulfilled,
		SubscriptionEventRevoked,
		SubscriptionEventScheduledActivated, SubscriptionEventRenewed,
		SubscriptionEventRenewalFailed, SubscriptionEventExpired,
	}
}

// SubscriptionPlan 套餐目录行（设计 §6.1 `subscription_plans`；raw SQL 面，无 ent 实体）。
//
// **只软删**（`DeletedAt`）：`subscriptions.plan_id` / `subscription_cycles.plan_id` 是
// NO ACTION 外键，硬删会让历史订阅 23503（0023 文件头不变量 ①）。存量订阅按已记录的
// 条款继续，套餐停用/软删只影响新单。
type SubscriptionPlan struct {
	ID          int64
	Name        string
	Description string
	PeriodKind  string // domain.PeriodKindDays / PeriodKindMonths
	PeriodCount int
	Price       int64 // 每周期价（单位）
	Allowance   int64 // 每周期授信（单位；0 = 纯权益套餐）
	// RenewAtCurrentPrice 自动续费按现价（`plans.price`）还是订阅成交价
	// （`subscriptions.price`，设计 D6）。D2a 不读它（续费在 E），但读写面必须带上。
	RenewAtCurrentPrice bool
	GroupID             *int64 // 订阅期授予的组（NULL = 不授予）
	ConcurrencyFloor    int    // 用户并发下限（0 = 不改）
	GraceDays           int    // 自动续费失败宽限天数（0..30）
	Enabled             bool
	Sort                int
	DeletedAt           *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// Subscription 订阅行（设计 §6.1 `subscriptions`）：**当前条款 + 时间真值**。
//
// `Status` 是派生载体（`domain.SubscriptionStatusOf`），唯一写点是 service 的
// `recomputeStatus`；`PeriodStart/PeriodEnd` 是单一时间真值（恒为网格的 B_m/B_{m+1}，
// m = 当前已发放槽号），`StartedAt/AnchorDay` 一旦写入永不改写。
type Subscription struct {
	ID               int64
	UserID           int64
	PlanID           int64
	PeriodKind       string
	PeriodCount      int
	Price            int64
	Allowance        int64
	GroupID          *int64
	ConcurrencyFloor int
	GraceDays        int
	Status           SubscriptionStatus
	Source           SubscriptionSource
	StartedAt        time.Time
	PeriodStart      time.Time
	PeriodEnd        time.Time
	AnchorDay        int
	AutoRenew        bool
	CanceledAt       *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// SubscriptionCycle 周期行（设计 §6.1 `subscription_cycles`）：不可变的「这一期卖了什么」。
//
// `(SubscriptionID, CycleIndex, Segment)` 是发放幂等闸门（0023 的
// `subscription_cycles_slot_key`）；`Segment = 0` 是首发，`1..` 是周期内升级段。
// 条款列是**快照**（与 `subscriptions` 上的当前条款是两个职责）。
type SubscriptionCycle struct {
	ID               int64
	SubscriptionID   int64
	CycleIndex       int
	Segment          int
	PlanID           int64
	PeriodKind       string
	PeriodCount      int
	Price            int64
	Allowance        int64
	GroupID          *int64
	ConcurrencyFloor int
	GraceDays        int
	PeriodStart      time.Time
	PeriodEnd        time.Time
	GrantedAmount    int64
	ProrationBP      int
	ChargedAmount    int64
	CreditDiscount   int64
	ChangeKind       *SubscriptionChangeKind
	// UnusedAmount 收口那一刻该周期授信剩余（`GREATEST(amount,0)`）。**只做报表**：
	// 不参与任何资金流、不结转、不被结算语句读取（设计 §6.1/§12）。
	UnusedAmount int64
	// GrantTempBalanceID 授信行 id（`amount > 0` 时回填；0 额周期为 nil）。
	GrantTempBalanceID *int64
	// OrderID 该周期的付款单（nil = 非付款触发：管理员补发/免单续发）。
	OrderID   *int64
	IssuedAt  time.Time
	SettledAt *time.Time
	// CloseReason 与 SettledAt 同生同灭（0023 的 `subscription_cycles_settled_check`）。
	CloseReason *SubscriptionCloseReason
}

// SubscriptionCyclePage 一份订阅的历史窗口。GrantID 取全部未收口段中的最新关联，不限于本页。
type SubscriptionCyclePage struct {
	Cycles  []*SubscriptionCycle
	Total   int64
	GrantID *int64
}

// SubscriptionEvent 状态迁移审计行（设计 §6.1 `subscription_events`；只增、带保留期）。
type SubscriptionEvent struct {
	ID             int64
	SubscriptionID int64
	CycleIndex     *int
	Action         string
	ActorKind      SubscriptionActorKind
	ActorID        int64
	// Detail jsonb：**只写非敏感值**（旧/新额度、plan id、原因）——不含邮箱/凭据。
	Detail    json.RawMessage
	CreatedAt time.Time
}

// SubscriptionOrderMeta 是订阅订单的 raw 列投影（`orders` 的 kind/subscription_id/
// cycle_index/segment）。
//
// **为什么需要它**：`orders` 的四列是 0023 的 raw 列，ent 实体不认识它们 ⇒
// `GetOrderByID`/`ListOrders` 返回的 `domain.Order` 里这四项恒为零值。任何要按
// `kind` 分支或按槽号履约的路径必须另走这个投影（raw SQL），不得相信 ent 读出的值。
type SubscriptionOrderMeta struct {
	OrderID        int64
	Kind           string
	SubscriptionID *int64
	CycleIndex     *int
	Segment        *int
}

// SubscriptionCycleSettlement 是 `closeCycle` 的一次结果（收口幂等的返回值）。
//
// `Applied=false` 表示该周期**此前已收口**：此时 Granted/Unused/Reason 是行内既存值
// （重放路径，不再零化授信、不再改写快照）。
type SubscriptionCycleSettlement struct {
	Applied bool
	Granted int64
	Unused  int64
	Reason  SubscriptionCloseReason
}

// NominalDayCount 返回一个周期的**名义天数**（设计 §7.5 的归一化日价分母）：
// `days → count`；`months → count × 30`（不是日历天数——名义日价只用于比较两个
// 套餐的贵贱，不用于折算金额）。未知 kind / count <= 0 ⇒ 0。
const nominalDaysPerMonth = 30

// NominalDayCount 报告套餐的名义周期天数。返回 0 表示参数非法（调用方必须拒绝/
// 拒绝升级，不得当成"免费"）。
func NominalDayCount(kind string, count int) int {
	if count <= 0 {
		return 0
	}
	switch kind {
	case PeriodKindDays:
		return count
	case PeriodKindMonths:
		return count * nominalDaysPerMonth
	}
	return 0
}

// DowngradeNotAllowed 报告「新套餐的归一化日价 ≤ 旧套餐」——设计 §7.5 的降级判据
// （降级路径只有「关掉自动续费、到期后重订」，服务端一律 400）。
//
// **128 位交叉相乘**：`newPrice/oldDays <= oldPrice/newDays` 等价于
// `newPrice × oldDays <= oldPrice × newDays`（两分母都是正数），全程整数、一次比较。
// 为什么禁止「各自整数除后再比」：价格单位是 1e-9 USD，日价除法会把
// `1e9+1/day` 与 `1e9/day` 判成相等 ⇒ 边界上的降级被静默放行（而它们差 1 单位）。
// 乘积上界：price ≤1e16（服务端上界）、days ≤1080 ⇒ 1.08e19 > MaxInt64 ⇒ 必须 128 位。
//
// 参数非法（kind/count 不合法）也返回 true：**拒绝**比放行安全（管理员看得到 400）。
func DowngradeNotAllowed(oldPrice int64, oldKind string, oldCount int, newPrice int64, newKind string, newCount int) bool {
	oldDays := NominalDayCount(oldKind, oldCount)
	newDays := NominalDayCount(newKind, newCount)
	if oldDays <= 0 || newDays <= 0 || newPrice < 0 || oldPrice < 0 {
		return true
	}
	newHi, newLo := bits.Mul64(uint64(newPrice), uint64(oldDays))
	oldHi, oldLo := bits.Mul64(uint64(oldPrice), uint64(newDays))
	if newHi != oldHi {
		return newHi < oldHi
	}
	return newLo <= oldLo
}
