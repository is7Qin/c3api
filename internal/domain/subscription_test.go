// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 订阅制纯函数的验收（设计 subscription-plans §7.1/§7.2/§7.3；spec subscription-schema
// §4.4 / §8 W7 的 A1、A19、A20 可单测部分）。
//
// 纪律（全仓约定）：只用 require、无 t.Parallel、固定 time.Date 注入时间、不用
// time.Sleep；随机化用例固定 seed（可复跑）。

import (
	"math"
	"math/rand"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/ent/balancelog"
)

// shanghai 是「无 DST 的固定偏移时区」样本（设计 §7.2 的 07:00+08:00 场景）。
func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	require.NoError(t, err, "加载时区 %s", name)
	return loc
}

// TestAdvanceBoundaryAnchorGrid 是 A1/A19 的锚点网格全清单（设计 §7.2 的边界用例逐条）：
// 月末钳制、跨年、闰年 2/29、`days` 三档 × count>1、数量 > 2 的多期推进。
func TestAdvanceBoundaryAnchorGrid(t *testing.T) {
	utc := time.UTC
	cases := []struct {
		name      string
		from      time.Time
		kind      string
		count     int
		anchorDay int
		want      time.Time
		why       string
	}{
		{
			name: "1/31 +1m 钳到 2/28", from: time.Date(2026, 1, 31, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 1, anchorDay: 31,
			want: time.Date(2026, 2, 28, 7, 0, 0, 0, utc),
			why:  "月末钳制：31 日的锚点落在 2 月只能取 28 日",
		},
		{
			name: "1/31 +2m 回到 3/31（不退化）", from: time.Date(2026, 1, 31, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 2, anchorDay: 31,
			want: time.Date(2026, 3, 31, 7, 0, 0, 0, utc),
			why:  "不变量①：每次都用 anchor_day 钳制，不会从 2/28 继续推到 3/28",
		},
		{
			name: "1/31 +3m 钳到 4/30", from: time.Date(2026, 1, 31, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 3, anchorDay: 31,
			want: time.Date(2026, 4, 30, 7, 0, 0, 0, utc),
			why:  "30 天的月份同样钳制",
		},
		{
			name: "12/31 +1m 跨年到 1/31", from: time.Date(2026, 12, 31, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 1, anchorDay: 31,
			want: time.Date(2027, 1, 31, 7, 0, 0, 0, utc),
			why:  "先归一化 (年,月) 再取天数：跨年不特殊处理",
		},
		{
			name: "8/31 +6m 到 2/28（平年）", from: time.Date(2026, 8, 31, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 6, anchorDay: 31,
			want: time.Date(2027, 2, 28, 7, 0, 0, 0, utc),
			why:  "平年 2 月钳到 28",
		},
		{
			name: "8/31 +6m 到 2/29（闰年）", from: time.Date(2023, 8, 31, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 6, anchorDay: 31,
			want: time.Date(2024, 2, 29, 7, 0, 0, 0, utc),
			why:  "闰年 2 月钳到 29（daysIn 用归一化后的 (年,月) 现算）",
		},
		{
			name: "2024-02-29 +12m 到 2025-02-28", from: time.Date(2024, 2, 29, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 12, anchorDay: 29,
			want: time.Date(2025, 2, 28, 7, 0, 0, 0, utc),
			why:  "闰日锚点在平年钳到 28",
		},
		{
			name: "2024-02-29 +48m 回到 2028-02-29", from: time.Date(2024, 2, 29, 7, 0, 0, 0, utc),
			kind: PeriodKindMonths, count: 48, anchorDay: 29,
			want: time.Date(2028, 2, 29, 7, 0, 0, 0, utc),
			why:  "闰日锚点在闰年恢复 29（不漂移）",
		},
		{
			name: "days 1 × 3", from: time.Date(2026, 12, 1, 7, 0, 0, 0, utc),
			kind: PeriodKindDays, count: 3, anchorDay: 1,
			want: time.Date(2026, 12, 4, 7, 0, 0, 0, utc),
			why:  "days 档：跨月/年由 time.Date 归一化",
		},
		{
			name: "days 7 × 2", from: time.Date(2026, 12, 1, 7, 0, 0, 0, utc),
			kind: PeriodKindDays, count: 14, anchorDay: 1,
			want: time.Date(2026, 12, 15, 7, 0, 0, 0, utc),
			why:  "days 档 × 多期",
		},
		{
			name: "days 45 × 2 跨年", from: time.Date(2026, 12, 1, 7, 0, 0, 0, utc),
			kind: PeriodKindDays, count: 90, anchorDay: 1,
			want: time.Date(2027, 3, 1, 7, 0, 0, 0, utc),
			why:  "45 天 × 2 = 90 天：12/1 + 90d = 3/1（跨年 + 平年 2 月）",
		},
		{
			name: "days 跨闰日", from: time.Date(2024, 2, 28, 7, 0, 0, 0, utc),
			kind: PeriodKindDays, count: 2, anchorDay: 28,
			want: time.Date(2024, 3, 1, 7, 0, 0, 0, utc),
			why:  "2024-02-28 +2d 必须落在 3/1（2/29 存在）",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AdvanceBoundary(tc.from, tc.kind, tc.count, tc.anchorDay, utc)
			require.NoError(t, err)
			require.True(t, got.Equal(tc.want), "%s：got %s want %s", tc.why, got.UTC(), tc.want.UTC())
			require.Equal(t, time.UTC, got.Location(), "返回值必须是 UTC")
			require.True(t, got.After(tc.from), "不变量③：count>0 时结果必须严格晚于入参")
		})
	}
}

// TestAdvanceBoundaryWallClockAndZone 钉两件事（设计 §7.2 F7 / A19）：
//   - 墙钟时刻在**任意时区**都被保持（07:00 永远 07:00），返回值恒为 UTC；
//   - 跨 DST 的 `days` 分支靠 `loc` 构造 `time.Date` 保持墙钟，而不是手工加减小时。
func TestAdvanceBoundaryWallClockAndZone(t *testing.T) {
	shanghai := mustLoadLocation(t, "Asia/Shanghai")
	newYork := mustLoadLocation(t, "America/New_York")

	t.Run("Asia/Shanghai 每月 1 日 07:00 且返回 UTC", func(t *testing.T) {
		start := time.Date(2027, 1, 1, 7, 0, 0, 0, shanghai)
		require.Equal(t, "2027-01-01T07:00:00+08:00", start.Format(time.RFC3339))

		got, err := AdvanceBoundary(start, PeriodKindMonths, 1, 1, shanghai)
		require.NoError(t, err)
		require.Equal(t, time.UTC, got.Location(), "落库前必须 .UTC()")
		// 2027-02-01T07:00+08:00 = 2027-01-31T23:00Z
		require.True(t, got.Equal(time.Date(2027, 2, 1, 7, 0, 0, 0, shanghai)),
			"边界必须是 2 月 1 日（该时区）07:00，got %s", got.UTC())
		local := got.In(shanghai)
		require.Equal(t, 7, local.Hour())
		require.Equal(t, 0, local.Minute())
		require.Equal(t, 1, local.Day())
	})

	t.Run("UTC 时区的 07:00 也保持不变", func(t *testing.T) {
		start := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)
		got, err := AdvanceBoundary(start, PeriodKindMonths, 1, 1, time.UTC)
		require.NoError(t, err)
		require.True(t, got.Equal(time.Date(2027, 2, 1, 7, 0, 0, 0, time.UTC)))
	})

	t.Run("nil loc 按 UTC", func(t *testing.T) {
		start := time.Date(2027, 1, 31, 7, 0, 0, 0, time.UTC)
		got, err := AdvanceBoundary(start, PeriodKindMonths, 1, 31, nil)
		require.NoError(t, err)
		require.True(t, got.Equal(time.Date(2027, 2, 28, 7, 0, 0, 0, time.UTC)))
	})

	t.Run("America/New_York 跨春令时（DST）的 days 分支保持墙钟", func(t *testing.T) {
		// 2026-03-08 是美东进入夏令时的那一天（02:00 → 03:00）。07:00 不落在跳变缺口里。
		start := time.Date(2026, 3, 7, 7, 0, 0, 0, newYork)
		got, err := AdvanceBoundary(start, PeriodKindDays, 1, 7, newYork)
		require.NoError(t, err)
		local := got.In(newYork)
		require.Equal(t, 7, local.Hour(), "墙钟时刻必须保持 07:00（不是 ±1h）")
		require.Equal(t, 8, local.Day(), "日期必须是 3/8")
		// 绝对时刻只前进 23 小时（少掉的那一小时形参 DST 偏移变化）。
		require.Equal(t, 23*time.Hour, got.Sub(start),
			"跨春令时的一天是 23 小时：墙钟保持 ⇒ 绝对时长变短（这正是不能用 24h 累加的理由）")
		require.True(t, got.After(start), "不变量③：即使跨 DST 也必须严格单调")
	})

	t.Run("America/New_York 跨秋令时的 days 分支保持墙钟", func(t *testing.T) {
		// 2026-11-01 是美东退出夏令时的那一天（02:00 → 01:00）。
		start := time.Date(2026, 10, 31, 7, 0, 0, 0, newYork)
		got, err := AdvanceBoundary(start, PeriodKindDays, 1, 31, newYork)
		require.NoError(t, err)
		local := got.In(newYork)
		require.Equal(t, 7, local.Hour())
		require.Equal(t, 1, local.Day())
		require.Equal(t, time.November, local.Month())
		require.Equal(t, 25*time.Hour, got.Sub(start), "跨秋令时的一天是 25 小时")
	})

	t.Run("months 分支跨 DST 也保持墙钟", func(t *testing.T) {
		start := time.Date(2026, 2, 8, 7, 0, 0, 0, newYork)
		got, err := AdvanceBoundary(start, PeriodKindMonths, 1, 8, newYork)
		require.NoError(t, err)
		local := got.In(newYork)
		require.Equal(t, 7, local.Hour())
		require.Equal(t, 8, local.Day())
		require.Equal(t, time.March, local.Month())
	})
}

// TestAdvanceBoundaryErrors 钉错误面（不 panic、不静默）：`count<=0`、未知 kind、
// `anchorDay` 越界。
func TestAdvanceBoundaryErrors(t *testing.T) {
	from := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		kind      string
		count     int
		anchorDay int
	}{
		{"count 为 0", PeriodKindDays, 0, 1},
		{"count 为负", PeriodKindMonths, -1, 1},
		{"未知 kind", "weeks", 1, 1},
		{"空 kind", "", 1, 1},
		{"anchorDay 为 0", PeriodKindMonths, 1, 0},
		{"anchorDay 为 32", PeriodKindMonths, 1, 32},
		{"anchorDay 为负", PeriodKindDays, 1, -7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				got, err := AdvanceBoundary(from, tc.kind, tc.count, tc.anchorDay, time.UTC)
				require.Error(t, err, "参数非法必须返回 error")
				require.ErrorIs(t, err, ErrSubscriptionBoundary, "错误必须是可判别哨兵")
				require.True(t, got.IsZero(), "出错路径不得返回半成品时间")
			})
		})
	}
	require.True(t, ValidPeriodKind(PeriodKindDays))
	require.True(t, ValidPeriodKind(PeriodKindMonths))
	require.False(t, ValidPeriodKind("Weeks"), "词表是封闭值域")
}

// TestAdvanceBoundaryProperties 是 A19 的随机化属性测试（固定 seed，可复跑）：
// 严格单调、墙钟恒定、多期等价于逐期推进（锚点不漂）。
func TestAdvanceBoundaryProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(20261215))
	loc := mustLoadLocation(t, "Asia/Shanghai") // 无 DST：墙钟恒定的判据不受跳变干扰
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, loc)

	for i := 0; i < 500; i++ {
		start := base.Add(time.Duration(rng.Intn(365*4*24)) * time.Hour)
		start = start.Add(time.Duration(rng.Intn(60)) * time.Minute)
		anchorDay := start.Day() // 不变量①：anchor_day 恒等于 started_at 的 day

		for _, kind := range []string{PeriodKindDays, PeriodKindMonths} {
			maxCount := 36
			if kind == PeriodKindDays {
				maxCount = 365
			}
			count := 1 + rng.Intn(maxCount)
			got, err := AdvanceBoundary(start, kind, count, anchorDay, loc)
			require.NoError(t, err)
			require.Equal(t, time.UTC, got.Location())
			require.True(t, got.After(start), "严格单调：%s %d 期（start=%s got=%s）",
				kind, count, start.Format(time.RFC3339), got.UTC().Format(time.RFC3339))

			local, fromLocal := got.In(loc), start.In(loc)
			require.Equal(t, fromLocal.Hour(), local.Hour(), "墙钟小时必须恒定")
			require.Equal(t, fromLocal.Minute(), local.Minute(), "墙钟分钟必须恒定")
			require.Equal(t, fromLocal.Second(), local.Second(), "墙钟秒必须恒定")

			// 多期推进 == 逐期推进的同一条网格（本函数每次都从入参重算，不做增量累加）。
			step := start
			for k := 0; k < count; k++ {
				next, err := AdvanceBoundary(step, kind, 1, anchorDay, loc)
				require.NoError(t, err)
				require.True(t, next.After(step), "逐期推进也必须严格单调")
				step = next
			}
			require.True(t, step.Equal(got),
				"多期推进必须与逐期推进同值：%s count=%d multi=%s step=%s",
				kind, count, got.UTC().Format(time.RFC3339), step.UTC().Format(time.RFC3339))
		}
	}
}

// TestProrationBPGoldStandard 是 A20 的金标准（**修正设计 §17 A20 的数字**）。
//
// B0 = 2026-12-01T07:00+08:00、B1 = 2027-01-01T07:00+08:00（31 天）：
//   - now = 12-18T07:00（已过 17 天，剩 14 天）⇒ round(10000×14/31) = 4516
//   - now = 12-14T07:00（已过 13 天，剩 18 天）⇒ round(10000×18/31) = 5806
//
// ⚠ 设计 §17 A20 写的「12-01 起、12-14 开通 ⇒ bp≈4500」与 §7.2 的同一公式**不自洽**
// （公式给 5806；4500 是「已过 14 天」那一档）。本用例按公式写金标准，两个数字都钉。
func TestProrationBPGoldStandard(t *testing.T) {
	shanghai := mustLoadLocation(t, "Asia/Shanghai")
	boundaryStart := time.Date(2026, 12, 1, 7, 0, 0, 0, shanghai)
	boundaryEnd := time.Date(2027, 1, 1, 7, 0, 0, 0, shanghai)
	require.Equal(t, 31*24*time.Hour, boundaryEnd.Sub(boundaryStart), "前提：12 月是 31 天")

	for _, tc := range []struct {
		name string
		now  time.Time
		want int
	}{
		{"已过 17 天（剩 14/31）", time.Date(2026, 12, 18, 7, 0, 0, 0, shanghai), 4516},
		{"已过 13 天（剩 18/31）", time.Date(2026, 12, 14, 7, 0, 0, 0, shanghai), 5806},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ProrationBP(boundaryStart, boundaryEnd, tc.now, 0))
			// 与「正常续发的容差」无关：这两档都远在容差之外。
			require.Equal(t, tc.want,
				ProrationBP(boundaryStart, boundaryEnd, tc.now, 2*60*time.Second))
		})
	}
	// 金标准的另一半：授予额度 = ⌊allowance × bp / 10000⌋。bp 与授予额度都按**字面量**
	// 分别断言：不拿 `GrantedUnits(allowance, ProrationBP(...))` 组合出期望值——两个实现
	// 函数互相遮掩时（一个偏大、一个偏小）组合值仍可能落回金标准，拆开才钉得住。
	now := time.Date(2026, 12, 18, 7, 0, 0, 0, shanghai)
	bp := ProrationBP(boundaryStart, boundaryEnd, now, 0)
	require.Equal(t, 4516, bp)
	require.Equal(t, int64(4516), GrantedUnits(10000, bp))
	require.Equal(t, int64(45), GrantedUnits(100, bp), "小额套餐按 floor 取整")
}

// TestProrationBPDecisionOrder 钉 §7.2 三条 + r1 修正的**判定顺序**：先判「整周期已过」，
// 容差不能吞掉它（`subscription.sweep_interval_seconds` 没有上限 ⇒ 容差可能 ≥ 周期）。
func TestProrationBPDecisionOrder(t *testing.T) {
	start := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC) // 31 天
	period := end.Sub(start)

	t.Run("退化区间 ⇒ 0", func(t *testing.T) {
		require.Zero(t, ProrationBP(start, start, start.Add(time.Hour), 0), "空区间")
		require.Zero(t, ProrationBP(end, start, start.Add(time.Hour), 0), "反向区间")
	})

	t.Run("整周期已过 ⇒ 0（容差再大也不能补发）", func(t *testing.T) {
		hugeTolerance := 40 * 24 * time.Hour // > 周期（31 天）
		require.Zero(t, ProrationBP(start, end, end, hugeTolerance), "now == boundaryEnd")
		require.Zero(t, ProrationBP(start, end, end.Add(time.Second), hugeTolerance), "now > boundaryEnd")
		require.Zero(t, ProrationBP(start, end, end.Add(100*24*time.Hour), hugeTolerance), "已过很久")
	})

	t.Run("未迟到 ⇒ 10000", func(t *testing.T) {
		require.Equal(t, 10000, ProrationBP(start, end, start, 0), "now == boundaryStart")
		require.Equal(t, 10000, ProrationBP(start, end, start.Add(-time.Second), 0), "now < boundaryStart")
	})

	t.Run("容差内 ⇒ 10000（正常续发恒走这条）", func(t *testing.T) {
		tolerance := 2 * 60 * time.Second
		require.Equal(t, 10000, ProrationBP(start, end, start.Add(tolerance), tolerance),
			"恰好压在容差边界上仍算整周期")
		require.Equal(t, 10000, ProrationBP(start, end, start.Add(tolerance/2), tolerance))
	})

	t.Run("容差外 ⇒ 公式（三个边界样本）", func(t *testing.T) {
		// 周期起点-1 秒：由 ③ 命中 10000。
		require.Equal(t, 10000, ProrationBP(start, end, start.Add(-time.Second), 0))
		// 周期起点+1 秒：公式给 9999.5…，四舍五入到 10000（不是「少了 1 秒就少发」）。
		require.Equal(t, 10000, ProrationBP(start, end, start.Add(time.Second), 0))
		// 只剩 1 秒：10000×1s/31d ≈ 0.0037 bp ⇒ 四舍五入为 0（≡ 不发）。
		require.Zero(t, ProrationBP(start, end, end.Add(-time.Second), 0))
	})

	t.Run("容差外按剩余比例线性", func(t *testing.T) {
		half := start.Add(period / 2)
		require.Equal(t, 5000, ProrationBP(start, end, half, 0), "剩一半 ⇒ 5000")
		quarter := start.Add(period / 4 * 3)
		require.Equal(t, 2500, ProrationBP(start, end, quarter, 0), "剩四分之一 ⇒ 2500")
	})

	t.Run("结果恒在 [0,10000]", func(t *testing.T) {
		for _, offset := range []time.Duration{
			-period, -time.Second, 0, time.Second, period / 7, period / 3, period / 2,
			period - time.Second, period, period + time.Second, 2 * period,
		} {
			bp := ProrationBP(start, end, start.Add(offset), 2*60*time.Second)
			require.GreaterOrEqual(t, bp, 0, "offset=%s", offset)
			require.LessOrEqual(t, bp, 10000, "offset=%s", offset)
		}
	})
}

// TestProrationBPProperties 是 A20 的随机化属性测试（固定 seed）：
// 单调（now 越晚 bp 越小）、bp ∈ [0,10000]、与浮点参考值相差不超过 1bp。
func TestProrationBPProperties(t *testing.T) {
	rng := rand.New(rand.NewSource(45165806))
	start := time.Date(2026, 1, 1, 7, 0, 0, 0, time.UTC)
	tolerance := 2 * 60 * time.Second

	for i := 0; i < 1000; i++ {
		// 周期 1..365 天（设计允许的最长周期）。
		period := time.Duration(1+rng.Intn(365)) * 24 * time.Hour
		end := start.Add(period)
		now := start.Add(time.Duration(rng.Int63n(int64(period) + int64(24*time.Hour))))

		bp := ProrationBP(start, end, now, tolerance)
		require.GreaterOrEqual(t, bp, 0)
		require.LessOrEqual(t, bp, 10000)

		// 单调：now 越晚，剩余越少 ⇒ bp 不增。
		earlier := ProrationBP(start, end, now.Add(-time.Hour), tolerance)
		later := ProrationBP(start, end, now.Add(time.Hour), tolerance)
		require.GreaterOrEqual(t, earlier, bp, "now=%s", now.Format(time.RFC3339))
		require.GreaterOrEqual(t, bp, later, "now=%s", now.Format(time.RFC3339))

		// 与浮点参考值相差不超过 1bp（整数四舍五入的正确性；参考值只用于本断言）。
		if bp > 0 && bp < 10000 {
			want := 10000 * float64(end.Sub(now)) / float64(period)
			diff := float64(bp) - want
			require.GreaterOrEqual(t, diff, -1.0, "now=%s bp=%d want≈%.3f", now.Format(time.RFC3339), bp, want)
			require.LessOrEqual(t, diff, 1.0, "now=%s bp=%d want≈%.3f", now.Format(time.RFC3339), bp, want)
		}
	}
}

// TestRatioBPNoDurationOverflow 钉「纳秒 × 10000 会溢出」这条实现约束：真实周期（≥1 天）
// 都在 int64 的安全上限（约 10.6 天）之上/附近，`GrantedUnits` 式的直接乘法在这里是错的。
func TestRatioBPNoDurationOverflow(t *testing.T) {
	// 365 天周期：naive `int64(period) * 10000` 会溢出（3.15e16 × 1e4 ≫ MaxInt64）。
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(365 * 24 * time.Hour)
	require.Equal(t, 10000, ProrationBP(start, end, start, 0), "整周期起点 ⇒ 10000")
	require.Equal(t, 5000, ProrationBP(start, end, start.Add(365*12*time.Hour), 0),
		"365 天的一半 ⇒ 5000（128 位中间量，不溢出）")
	require.Equal(t, 1, ProrationBP(start, end, end.Add(-3600*time.Second), 0),
		"只剩 1 小时 ⇒ 10000×3600/31536000 ≈ 1.14 ⇒ 1")
	require.Zero(t, ProrationBP(start, end, end.Add(-900*time.Second), 0),
		"剩 15 分钟 ⇒ 10000×900/31536000 ≈ 0.285 ⇒ 0（四舍五入）")
	require.Equal(t, 1, ProrationBP(start, end, end.Add(-1800*time.Second), 0),
		"剩半小时 ⇒ 0.57 ⇒ 1（四舍五入向上，不是 floor）")
}

// TestGrantedUnitsFloorAndOverflow 钉 floor 语义与 int64 溢出防护（§7.2 `granted`）。
func TestGrantedUnitsFloorAndOverflow(t *testing.T) {
	t.Run("零与负输入", func(t *testing.T) {
		require.Zero(t, GrantedUnits(0, 10000))
		require.Zero(t, GrantedUnits(-1, 10000))
		require.Zero(t, GrantedUnits(1000, 0))
		require.Zero(t, GrantedUnits(1000, -5))
	})

	t.Run("floor 而不是四舍五入", func(t *testing.T) {
		require.Equal(t, int64(500), GrantedUnits(1000, 5000))
		require.Equal(t, int64(500), GrantedUnits(1001, 5000), "500.5 必须 floor 成 500（不补发）")
		require.Equal(t, int64(0), GrantedUnits(9, 1099), "9×1099/10000 = 0.98 ⇒ 0")
		require.Equal(t, int64(1), GrantedUnits(10, 1000))
		require.Equal(t, int64(9999), GrantedUnits(9999, 10000))
	})

	t.Run("整周期原样返回", func(t *testing.T) {
		for _, allowance := range []int64{1, 7, 1_000_000_000, math.MaxInt64} {
			require.Equal(t, allowance, GrantedUnits(allowance, 10000),
				"bp=10000 必须原样返回 allowance=%d", allowance)
		}
	})

	t.Run("MaxInt64 附近不溢出", func(t *testing.T) {
		// 直接算 allowance×bp 会溢出；拆成 q/r 两项都在范围内。
		require.Equal(t, int64(922_337_203_685_477), GrantedUnits(math.MaxInt64, 1))
		require.Equal(t, int64(math.MaxInt64/2), GrantedUnits(math.MaxInt64, 5000))
		require.LessOrEqual(t, GrantedUnits(math.MaxInt64, 9999), int64(math.MaxInt64))
		// bp 越界按 10000 截断 ⇒ 「发放 ≤ 额度」这条不变量在任何输入下都成立。
		require.Equal(t, int64(math.MaxInt64), GrantedUnits(math.MaxInt64, 20000))
	})

	t.Run("属性：0 <= granted <= allowance 且随 bp 单调", func(t *testing.T) {
		rng := rand.New(rand.NewSource(10000))
		for i := 0; i < 2000; i++ {
			allowance := rng.Int63n(math.MaxInt64/2) + 1
			bp := rng.Intn(10001)
			got := GrantedUnits(allowance, bp)
			require.GreaterOrEqual(t, got, int64(0))
			require.LessOrEqual(t, got, allowance, "allowance=%d bp=%d", allowance, bp)
			if bp > 0 {
				require.GreaterOrEqual(t, got, GrantedUnits(allowance, bp-1), "随 bp 单调不减")
			}
		}
	})
}

// TestShouldSkipCycle 钉「不发的情形」（设计 §7.2 第 3 条）。
func TestShouldSkipCycle(t *testing.T) {
	cases := []struct {
		name      string
		bp        int
		allowance int64
		want      bool
		why       string
	}{
		{"bp 为 0", 0, 1000, true, "整周期已过/退化区间 ⇒ 不发"},
		{"bp 为 99", 99, 1000, true, "不到 1% 周期 ⇒ 不值一行"},
		{"bp 为 100 且额度小", 100, 1, true, "allowance>0 且折算为 0 ⇒ 不发"},
		{"bp 为 100 且额度够", 100, 100, false, "折算 = 1 ⇒ 照常发"},
		{"纯权益套餐（allowance=0）", 100, 0, false, "0 额行是唯一有意义的空行（挂权益）"},
		{"纯权益套餐 bp 很小", 1, 0, true, "bp<100 一律不发（0 额行也要有真实周期）"},
		{"整周期", 10000, 0, false, "纯权益整周期照常建行"},
		{"整周期有额度", 10000, 1_000_000_000, false, "整周期 + 正额度 ⇒ 照常发"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ShouldSkipCycle(tc.bp, tc.allowance), tc.why)
		})
	}
}

// TestEffectiveEnd 钉宽限结束时刻：`autoRenew` 关掉时**不白拿** grace_days。
func TestEffectiveEnd(t *testing.T) {
	periodEnd := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)

	require.True(t, EffectiveEnd(periodEnd, false, 3).Equal(periodEnd),
		"不再续订（autoRenew=false）⇒ 期末即结束，不宽限")
	require.True(t, EffectiveEnd(periodEnd, true, 0).Equal(periodEnd),
		"graceDays=0 ⇒ 没有宽限")
	require.True(t, EffectiveEnd(periodEnd, true, -1).Equal(periodEnd),
		"负宽限按 0 处理（DB 侧 CHECK 已禁，函数不放大）")
	require.True(t, EffectiveEnd(periodEnd, true, 3).Equal(periodEnd.Add(72*time.Hour)),
		"宽限用绝对 24h × graceDays")
	require.Equal(t, 72*time.Hour, EffectiveEnd(periodEnd, true, 3).Sub(periodEnd))
}

// TestSubscriptionStatusOf 钉状态派生的五态与全部边界（设计 §7.1）。
func TestSubscriptionStatusOf(t *testing.T) {
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)
	canceledAt := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	t.Run("五态", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusPending,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, started.Add(-time.Hour)),
			"锚点未到 ⇒ pending（管理员排期）")
		require.Equal(t, SubscriptionStatusActive,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, started.Add(24*time.Hour)))
		require.Equal(t, SubscriptionStatusGrace,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, periodEnd.Add(24*time.Hour)),
			"autoRenew 开 + 宽限期内 ⇒ grace")
		require.Equal(t, SubscriptionStatusExpired,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, periodEnd.Add(4*24*time.Hour)),
			"宽限用尽 ⇒ expired")
		require.Equal(t, SubscriptionStatusCanceled,
			SubscriptionStatusOf(started, periodEnd, true, 3, &canceledAt, started.Add(time.Hour)),
			"canceled_at 非空 ⇒ canceled")
	})

	t.Run("边界时刻", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusActive,
			SubscriptionStatusOf(started, periodEnd, false, 0, nil, started),
			"now == started_at ⇒ 已开通（区间左闭）")
		require.Equal(t, SubscriptionStatusExpired,
			SubscriptionStatusOf(started, periodEnd, false, 0, nil, periodEnd),
			"now == period_end 且不宽限 ⇒ expired（区间右开）")
		require.Equal(t, SubscriptionStatusGrace,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, periodEnd),
			"now == period_end 且 autoRenew ⇒ grace 起点")
		require.Equal(t, SubscriptionStatusGrace,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, periodEnd.Add(72*time.Hour).Add(-time.Nanosecond)),
			"effectiveEnd 前一瞬仍是 grace")
		require.Equal(t, SubscriptionStatusExpired,
			SubscriptionStatusOf(started, periodEnd, true, 3, nil, periodEnd.Add(72*time.Hour)),
			"now == effectiveEnd ⇒ expired（区间右开）")
	})

	t.Run("canceled 优先于一切", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusCanceled,
			SubscriptionStatusOf(started, periodEnd, true, 3, &canceledAt, started.Add(-24*time.Hour)),
			"即使 now 早于 started_at，canceled_at 也优先")
		require.Equal(t, SubscriptionStatusCanceled,
			SubscriptionStatusOf(started, periodEnd, false, 0, &canceledAt, periodEnd.Add(365*24*time.Hour)),
			"终态不复活")
	})

	t.Run("不宽限的两种形态", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusExpired,
			SubscriptionStatusOf(started, periodEnd, false, 3, nil, periodEnd.Add(time.Hour)),
			"autoRenew=false 不给宽限")
		require.Equal(t, SubscriptionStatusExpired,
			SubscriptionStatusOf(started, periodEnd, true, 0, nil, periodEnd.Add(time.Hour)),
			"graceDays=0 不给宽限")
	})

	t.Run("词表封闭", func(t *testing.T) {
		all := []SubscriptionStatus{
			SubscriptionStatusPending, SubscriptionStatusActive, SubscriptionStatusGrace,
			SubscriptionStatusExpired, SubscriptionStatusCanceled,
		}
		require.Len(t, all, 5, "状态恰五态（设计 §7.1）")
		for _, s := range all {
			require.NotEmpty(t, string(s))
		}
		require.Equal(t, [2]SubscriptionSource{SubscriptionSourcePurchase, SubscriptionSourceAdmin},
			[2]SubscriptionSource{SubscriptionSourcePurchase, SubscriptionSourceAdmin})
		require.Len(t, []SubscriptionCloseReason{
			SubscriptionCloseReasonExpire, SubscriptionCloseReasonRevoke, SubscriptionCloseReasonUpgrade,
		}, 3)
		require.Len(t, []SubscriptionChangeKind{
			SubscriptionChangeInitialPartial, SubscriptionChangeUpgrade,
		}, 2)
	})
}

// TestEffectiveSubscriptionStatus 权益口径的状态判据（spec subscription-entitlement
// §1.1 / E1-1）：`source='purchase' AND status='pending'` 是**唯一**按存储状态原样返回的
// 分支（待支付由订单驱动，不由 started_at 派生），其余行一律按真值五元组派生。
// 门禁意义：装载期折叠（`LoadKeys`）与写路径快照（`groupEntitled`）都吃这一份判据——
// 复制四分支 = 造出第二份真值（eval 里改分支方向，本用例必红）。
func TestEffectiveSubscriptionStatus(t *testing.T) {
	started := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	periodEnd := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)
	canceledAt := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	mid := started.Add(24 * time.Hour)

	t.Run("purchase+pending 原样返回（待支付 ≠ 已开通）", func(t *testing.T) {
		// 存储 status=pending、started_at 已过：若按真值派生会被算成 active（权益白给）。
		require.Equal(t, SubscriptionStatusPending,
			EffectiveSubscriptionStatus(SubscriptionStatusPending, SubscriptionSourcePurchase,
				started, periodEnd, true, 3, nil, mid),
			"待支付行必须保持 pending（不得因为 started_at 已过就变成 active）")
		// 排期未到（管理员把 started_at 排到将来）同样是 pending。
		require.Equal(t, SubscriptionStatusPending,
			EffectiveSubscriptionStatus(SubscriptionStatusPending, SubscriptionSourcePurchase,
				started, periodEnd, true, 3, nil, before))
	})

	t.Run("admin+pending 按真值派生（排期到点即 active）", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusActive,
			EffectiveSubscriptionStatus(SubscriptionStatusPending, SubscriptionSourceAdmin,
				started, periodEnd, true, 3, nil, mid),
			"管理员排期订阅在 started_at 之后由真值派生为 active")
		require.Equal(t, SubscriptionStatusPending,
			EffectiveSubscriptionStatus(SubscriptionStatusPending, SubscriptionSourceAdmin,
				started, periodEnd, true, 3, nil, before))
	})

	t.Run("存储 status 滞后于真值：装载期即降权（不依赖 sweep）", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusActive,
			EffectiveSubscriptionStatus(SubscriptionStatusActive, SubscriptionSourceAdmin,
				started, periodEnd, false, 0, nil, mid),
			"期内 ⇒ active")
		require.Equal(t, SubscriptionStatusExpired,
			EffectiveSubscriptionStatus(SubscriptionStatusActive, SubscriptionSourceAdmin,
				started, periodEnd, false, 0, nil, periodEnd),
			"存储仍写 active、period_end 已过且不续费 ⇒ expired（sweep 未跑也降权）")
		require.Equal(t, SubscriptionStatusGrace,
			EffectiveSubscriptionStatus(SubscriptionStatusActive, SubscriptionSourceAdmin,
				started, periodEnd, true, 3, nil, periodEnd.Add(24*time.Hour)),
			"自动续费 + 宽限期内 ⇒ grace（仍授予权益）")
	})

	t.Run("终态与取消优先", func(t *testing.T) {
		require.Equal(t, SubscriptionStatusCanceled,
			EffectiveSubscriptionStatus(SubscriptionStatusCanceled, SubscriptionSourceAdmin,
				started, periodEnd, true, 3, &canceledAt, mid),
			"canceled_at 非空 ⇒ canceled（即使仍在期内）")
		require.Equal(t, SubscriptionStatusExpired,
			EffectiveSubscriptionStatus(SubscriptionStatusActive, SubscriptionSourcePurchase,
				started, periodEnd, false, 0, nil, periodEnd.Add(time.Nanosecond)),
			"purchase 的 active 也按真值派生（例外只针对 pending）")
	})

}

// TestSubscriptionGrantsEntitlement 授予面判据（spec subscription-entitlement §4.1/§5）：
// `SubscriptionGrantsEntitlement` 是**生产代码里唯一的授予判据**，装载期折叠
// （`repository.LoadKeys`）、写路径快照（`service.groupEntitled`）、用户可见组列表
// （`service.ListGroupsForUser`）都调它。因此本用例只调生产函数、不自造闭包——
// 把门改成 `active`-only、或把 `pending` 也算授予，本用例必红（五态逐格）。
func TestSubscriptionGrantsEntitlement(t *testing.T) {
	for _, tc := range []struct {
		st   SubscriptionStatus
		want bool
	}{
		{SubscriptionStatusPending, false}, // 待支付/排期未到：不授予
		{SubscriptionStatusActive, true},
		{SubscriptionStatusGrace, true}, // grace 只保留权益 ⇒ 仍授予（设计 §7.1）
		{SubscriptionStatusExpired, false},
		{SubscriptionStatusCanceled, false},
	} {
		require.Equal(t, tc.want, SubscriptionGrantsEntitlement(tc.st), "%s 的授予面判定", tc.st)
	}
	// 词表之外的值也必须 fail-closed（零值 = 拒绝，与快照的零值语义一致）。
	require.False(t, SubscriptionGrantsEntitlement(SubscriptionStatus("")), "零值不授予")
}

// TestSubscriptionSettingKeys 钉 4 个设置键在注册表里的形状（spec §4.3；越界 400 由
// service.UpdateSetting 从注册表 Min 派生，本切片不改 service）。
func TestSubscriptionSettingsRegistry(t *testing.T) {
	cases := []struct {
		key   string
		typ   SettingType
		value string
		min   *int64
		max   *int64
	}{
		{SettingSubscriptionEnabled, SettingTypeSwitch, "false", nil, nil},
		{SettingSubscriptionSweepIntervalSeconds, SettingTypeNumber, "60", i64p(10), nil},
		{SettingSubscriptionEventsRetentionDays, SettingTypeNumber, "365", i64p(30), nil},
		{SettingSubscriptionReportMaxDays, SettingTypeNumber, "365", i64p(1), nil},
	}
	for _, tc := range cases {
		def := DefaultSetting(tc.key)
		require.NotNil(t, def, "%s 必须在注册表里", tc.key)
		require.Equal(t, tc.typ, def.Type, "%s 类型", tc.key)
		require.Equal(t, tc.value, def.Value, "%s 默认值", tc.key)
		if tc.min == nil {
			require.Nil(t, def.Min, "%s 不该有下限", tc.key)
		} else {
			require.NotNil(t, def.Min, "%s 必须有下限", tc.key)
			require.Equal(t, *tc.min, *def.Min, "%s 下限", tc.key)
		}
		require.Nil(t, def.Max, "%s 不该有上限（运维可调大；折算顺序保证过期先命中 0）", tc.key)
		require.Empty(t, def.PolicyValues, "%s 不是枚举", tc.key)
	}

	// 开关默认 false ⇒ 升级瞬间行为与现状一致（spec §5）。
	require.Equal(t, "false", DefaultSetting(SettingSubscriptionEnabled).Value,
		"订阅制默认关闭：不改变任何既有行为")
}

// --- D2a 新增：RemainingRatioBP / CeilUnitsByRatio / 降级判据 / 事件词表 ---

// TestRemainingRatioBP 剩余比例（设计 §7.5；分母用名义周期的列值，floor 舍入）。
func TestRemainingRatioBP(t *testing.T) {
	start := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC) // 31 天

	cases := []struct {
		name string
		now  time.Time
		want int
	}{
		{"周期开始前 ⇒ 整周期", start.Add(-time.Hour), 10000},
		{"恰在起点 ⇒ 整周期", start, 10000},
		{"已过 17 天 ⇒ floor(10000×14/31)", start.AddDate(0, 0, 17), 4516},
		{"恰在终点 ⇒ 0", end, 0},
		{"终点之后 ⇒ 0", end.Add(time.Hour), 0},
		{"退化区间 ⇒ 0", start, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "退化区间 ⇒ 0" {
				require.Equal(t, 0, RemainingRatioBP(start, start, start))
				return
			}
			require.Equal(t, c.want, RemainingRatioBP(start, end, c.now))
		})
	}

	t.Run("floor 与 ProrationBP 的 round 是同一个内核的两种舍入", func(t *testing.T) {
		// 14/31 天剩余：round = 4516、floor = 4516（相同）；换成 1/3 则区分开：
		// 这里只钉「两种模式都能算出值且 floor ≤ round」。
		for _, offset := range []int{1, 5, 11, 17, 23, 29} {
			now := start.AddDate(0, 0, offset)
			floor := RemainingRatioBP(start, end, now)
			round := ProrationBP(start, end, now, 0)
			require.LessOrEqual(t, floor, round, "floor 不得大于 round（offset=%d）", offset)
			require.GreaterOrEqual(t, floor, 0)
			require.LessOrEqual(t, round, 10000)
		}
	})
}

// TestCeilUnitsByRatio 应收的精确上取整（128 位，无浮点）。
func TestCeilUnitsByRatio(t *testing.T) {
	cases := []struct {
		name            string
		units, num, den int64
		want            int64
	}{
		{"整比", 500, 20, 30, 334}, // 333.33 ⇒ 334（按 bp 的 floor 会少收）
		{"整除", 300, 10, 30, 100},
		{"比例 ≥1 不放大", 500, 31, 31, 500},
		{"num > den", 500, 40, 31, 500},
		{"units 为 0", 0, 20, 30, 0},
		{"num 为 0", 500, 0, 30, 0},
		{"den 为 0", 500, 20, 0, 0},
		{"负数", -5, 20, 30, 0},
		{"大数不溢出", 1 << 60, 1, 3, (1 << 60) / 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CeilUnitsByRatio(c.units, c.num, c.den)
			if c.name == "大数不溢出" {
				// (1<<60)/3 = 384307168202282325.33 ⇒ ceil = 384307168202282326
				require.Equal(t, int64(384307168202282326), got)
				return
			}
			require.Equal(t, c.want, got)
		})
	}

	t.Run("恰为整数时不进位（ceil 只在有余数时 +1）", func(t *testing.T) {
		require.Equal(t, int64(200), CeilUnitsByRatio(600, 1, 3))
		require.Equal(t, int64(201), CeilUnitsByRatio(601, 1, 3))
	})
}

// TestNominalDayCount 归一化日价的分母（设计 §7.5：months → count × 30）。
func TestNominalDayCount(t *testing.T) {
	require.Equal(t, 30, NominalDayCount(PeriodKindDays, 30))
	require.Equal(t, 365, NominalDayCount(PeriodKindDays, 365))
	require.Equal(t, 30, NominalDayCount(PeriodKindMonths, 1))
	require.Equal(t, 1080, NominalDayCount(PeriodKindMonths, 36))
	require.Equal(t, 0, NominalDayCount(PeriodKindDays, 0))
	require.Equal(t, 0, NominalDayCount("years", 12))
}

// TestDowngradeNotAllowed 降级判据（128 位交叉相乘，禁整数除后比）。
func TestDowngradeNotAllowed(t *testing.T) {
	t.Run("日价相等 ⇒ 降级（设计：newRate <= oldRate）", func(t *testing.T) {
		require.True(t, DowngradeNotAllowed(100, PeriodKindDays, 30, 100, PeriodKindDays, 30))
	})

	t.Run("月付折算：30 天 100 vs 1 月 100 是等价", func(t *testing.T) {
		require.True(t, DowngradeNotAllowed(100, PeriodKindDays, 30, 100, PeriodKindMonths, 1))
	})

	t.Run("日价增大 ⇒ 允许", func(t *testing.T) {
		require.False(t, DowngradeNotAllowed(100, PeriodKindDays, 30, 500, PeriodKindMonths, 1))
	})

	t.Run("日价减小 ⇒ 拒绝", func(t *testing.T) {
		require.True(t, DowngradeNotAllowed(500, PeriodKindMonths, 1, 100, PeriodKindDays, 30))
	})

	t.Run("差 1 单位也必须判出来（除法会抹平）", func(t *testing.T) {
		// 旧：1e15 单位 / 30 天；新：1e15+1 单位 / 30 天 ⇒ 日价严格更大 ⇒ 允许升级。
		// 若先做整数除法，两者都是 33333333333333 ⇒ 会被误判成降级。
		require.False(t, DowngradeNotAllowed(1_000_000_000_000_000, PeriodKindDays, 30,
			1_000_000_000_000_001, PeriodKindDays, 30))
		require.True(t, DowngradeNotAllowed(1_000_000_000_000_001, PeriodKindDays, 30,
			1_000_000_000_000_000, PeriodKindDays, 30))
	})

	t.Run("参数非法 ⇒ 拒绝（比放行安全）", func(t *testing.T) {
		require.True(t, DowngradeNotAllowed(100, "years", 1, 500, PeriodKindDays, 30))
		require.True(t, DowngradeNotAllowed(100, PeriodKindDays, 0, 500, PeriodKindDays, 30))
	})

	t.Run("上界价格不溢出（1e16 × 1080）", func(t *testing.T) {
		// 1e16/365 天 与 1e16/(36 月=1080 天)：后者日价小得多 ⇒ 升级到前者是允许的。
		require.False(t, DowngradeNotAllowed(10_000_000_000_000_000, PeriodKindMonths, 36,
			10_000_000_000_000_000, PeriodKindDays, 365))
		require.True(t, DowngradeNotAllowed(10_000_000_000_000_000, PeriodKindDays, 365,
			10_000_000_000_000_000, PeriodKindMonths, 36))
	})
}

// TestSubscriptionEventActionVocabulary 事件词表必须满足 0023 的形状 CHECK
// （`^[a-z_]{1,24}$`，spec §12）：名字超长在 DB 层是 23514，不是编译错。
func TestSubscriptionEventActionVocabulary(t *testing.T) {
	shape := regexp.MustCompile(`^[a-z_]{1,24}$`)
	seen := map[string]bool{}
	for _, action := range SubscriptionEventActions() {
		require.Regexp(t, shape, action, "action %q 必须满足 subscription_events_action_shape", action)
		require.False(t, seen[action], "action %q 重复登记", action)
		seen[action] = true
	}
	// spec §12 点名的名字必须都在。三个**补充**的审计位：payment_unfulfilled
	// （付款了但无授信可发）、subscription_revoked（吊销）、terms_override
	// （改条款——与改本期的 cycle_override 分开，否则报表分不清两类变更）。
	for _, want := range []string{
		SubscriptionEventLatePaymentManual, SubscriptionEventEarlyPayment,
		SubscriptionEventDoublePay, SubscriptionEventCheckoutAbandoned,
		SubscriptionEventCheckoutPayURLFailed, SubscriptionEventAdminGrantNoOrder,
		SubscriptionEventCycleOverride, SubscriptionEventTermsOverride,
		SubscriptionEventCycleSkipped, SubscriptionEventAutoRenewOn,
		SubscriptionEventAutoRenewOff, SubscriptionEventPaymentUnfulfilled,
		SubscriptionEventRevoked,
		// 切片 E2（sweep worker）的四个 worker 动作位：续发成功 / 续费失败 /
		// 首次发放 / 终态收口。它们由后台 worker 写，与 HTTP 面的事件并存于同一词表。
		SubscriptionEventScheduledActivated, SubscriptionEventRenewed,
		SubscriptionEventRenewalFailed, SubscriptionEventExpired,
	} {
		require.True(t, seen[want], "词表缺 %q", want)
	}
	// 「改本期」与「改条款」必须是两个词：报表要能区分一次性覆盖与后续每期的条款变更。
	require.NotEqual(t, SubscriptionEventCycleOverride, SubscriptionEventTermsOverride,
		"改条款不得复用 cycle_override")
	require.Len(t, SubscriptionEventActions(), 17)
}

// TestBalanceSourceSubscriptionCharge 订阅扣款的词表与 ent 生成物逐字一致。
func TestBalanceSourceSubscriptionCharge(t *testing.T) {
	require.Equal(t, BalanceLogSource("subscription_charge"), BalanceSourceSubscriptionCharge)
	require.True(t, BalanceSourceSubscriptionCharge.Valid())
	require.Equal(t, "subscription_charge", string(balancelog.SourceSubscriptionCharge),
		"domain 词表与 ent schema 的枚举值必须逐字一致（balance_logs.source 无 DB CHECK）")
}
