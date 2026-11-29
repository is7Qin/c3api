// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_admission_test.go 钉住 C1/C2 的两条机制与调度抖动（spec §8.3）。
//
// 这一批全部是**纯进程内**的证据：不需要库、不需要上游。它们各自对应一个具体
// 的错误实现，变异测试直接打在这里（见报告）。

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestByteBudgetTextVsImage 是 **C2 的锚点**，也是「字节计量而非槽位计数」的
// 唯一机械证据：
//
//	全文本：512 MiB / 4 MiB = 128 次全成功，**第 129 次失败**
//	全图片：512 MiB / 16 MiB = 32 次全成功，**第 33 次失败**
//
// ⚠ 128 与 32 **不得**在任何源码里写成常量：它们是 probeByteCap 与
// byteCostText/byteCostImage 的商。本测试也是算出来的（n := cap / cost）。
//
// 若实现按「槽位（请求数）」计量，文本与图片的并发数会相同 ⇒ 本测试红。
func TestByteBudgetTextVsImage(t *testing.T) {
	for _, tc := range []struct {
		name string
		cost int64
	}{
		{"文本", byteCostText},
		{"图片", byteCostImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newByteBudget(probeByteCap)
			// 自然并发 = cap / cost（算出来的，不是常量）。
			want := int(probeByteCap / tc.cost)

			releases := make([]func(), 0, want)
			for i := 0; i < want; i++ {
				rel, ok := b.tryAcquire(tc.cost)
				require.True(t, ok, "%s：第 %d 次必须成功", tc.name, i+1)
				releases = append(releases, rel)
			}
			// 第 want+1 次必须失败（预算刚好用尽）。
			rel, ok := b.tryAcquire(tc.cost)
			require.False(t, ok, "%s：第 %d 次必须失败（预算已满）", tc.name, want+1)
			require.Nil(t, rel)
			require.Equal(t, probeByteCap, b.usedBytes(), "失败的那次不得记账")

			for _, r := range releases {
				r()
			}
			require.Zero(t, b.usedBytes(), "全部释放后必须回到 0")
		})
	}

	// 两种形状的自然并发必须**不同**：相同就意味着实现按请求数计量。
	textN := probeByteCap / byteCostText
	imageN := probeByteCap / byteCostImage
	require.NotEqual(t, textN, imageN,
		"文本与图片的自然并发必须不同——按槽位计量的实现会让它们相等")
	require.Equal(t, int64(4), textN/imageN, "图片成本是文本的 4 倍 ⇒ 并发数是 1/4")
}

// TestByteBudgetReleaseIsIdempotent 钉住 sync.OnceFunc：重复 release 是 no-op。
//
// 裸闭包会把 used 减两次 ⇒ used 变负 ⇒「剩余额度」虚增 ⇒ **静默突破 C2 上界**。
// 这是静默的，没有这条测试就会一路跑到 OOM。
func TestByteBudgetReleaseIsIdempotent(t *testing.T) {
	b := newByteBudget(probeByteCap)
	rel, ok := b.tryAcquire(byteCostText)
	require.True(t, ok)

	rel()
	require.Zero(t, b.usedBytes())
	rel() // 第二次：必须是 no-op
	require.Zero(t, b.usedBytes(), "重复 release 不得把 used 减成负数")

	// 反向证据：如果 used 变成负数，下一次 tryAcquire 会「成功」得毫无道理。
	// 这里直接验证「剩余额度没有虚增」：用满整个 cap 必须仍然只能恰好装满。
	full := newByteBudget(probeByteCap)
	rel1, _ := full.tryAcquire(byteCostText)
	rel1()
	rel1()
	n := int(probeByteCap / byteCostText)
	for i := 0; i < n; i++ {
		_, ok := full.tryAcquire(byteCostText)
		require.True(t, ok, "第 %d 次必须成功", i+1)
	}
	_, ok = full.tryAcquire(byteCostText)
	require.False(t, ok, "额度不得因重复 release 而虚增")
}

// TestByteBudgetOversizeRequestFails：n > cap ⇒ 恒失败且不改变 used。
//
// 超发会静默突破 C2 上界。
func TestByteBudgetOversizeRequestFails(t *testing.T) {
	b := newByteBudget(probeByteCap)
	rel, ok := b.tryAcquire(probeByteCap + 1)
	require.False(t, ok)
	require.Nil(t, rel)
	require.Zero(t, b.usedBytes(), "失败的请求不得记账")

	// 非正值同样是配置错误。
	for _, n := range []int64{0, -1, math.MinInt64} {
		rel, ok := b.tryAcquire(n)
		require.False(t, ok, "n=%d 必须失败（不可超发/不可零占用）", n)
		require.Nil(t, rel)
	}
	require.Zero(t, b.usedBytes())
}

// TestByteBudgetReleaseRestoresCapacity：抢满后 release 一次 ⇒ 恰好能再抢同尺寸一次。
func TestByteBudgetReleaseRestoresCapacity(t *testing.T) {
	b := newByteBudget(probeByteCap)
	n := int(probeByteCap / byteCostImage)
	var last func()
	for i := 0; i < n; i++ {
		rel, ok := b.tryAcquire(byteCostImage)
		require.True(t, ok)
		last = rel
	}
	_, ok := b.tryAcquire(byteCostImage)
	require.False(t, ok)

	last()
	_, ok = b.tryAcquire(byteCostImage)
	require.True(t, ok, "释放一次必须恰好让出一份额度")
	_, ok = b.tryAcquire(byteCostImage)
	require.False(t, ok, "只让出一份，不能多")
}

// TestByteBudgetNilAndZeroCapAreSafe：nil / cap<=0 不 panic，且恒失败（fail-closed）。
func TestByteBudgetNilAndZeroCapAreSafe(t *testing.T) {
	var nilBudget *byteBudget
	rel, ok := nilBudget.tryAcquire(byteCostText)
	require.False(t, ok, "nil 预算必须 fail-closed，不得 panic")
	require.Nil(t, rel)
	require.Zero(t, nilBudget.usedBytes())

	zero := newByteBudget(0)
	_, ok = zero.tryAcquire(byteCostText)
	require.False(t, ok, "cap=0 是配置错误：任何请求都必须失败")
}

// TestAccountFlightPerAccount 是 **C1 的锚点**：同一账号并发两次 ⇒ 第二次 skip；
// 不同账号并发 ⇒ 都成功。
//
// 变异测试：把 map 键改成 ruleID ⇒「不同账号」那半边会红（见报告）。
func TestAccountFlightPerAccount(t *testing.T) {
	f := newAccountFlight()

	require.True(t, f.tryAcquire(1001), "第一次占用必须成功")
	require.False(t, f.tryAcquire(1001), "同一账号第二次必须 skip（同账号并发=1）")
	require.True(t, f.tryAcquire(1002), "**不同**账号必须能同时占用（键是 accountID，不是全局互斥）")
	require.True(t, f.tryAcquire(1003), "第三个不同账号也成功")
	require.Equal(t, 3, f.inFlight())

	f.release(1001)
	require.True(t, f.tryAcquire(1001), "释放后可再次占用")
	require.Equal(t, 3, f.inFlight())
}

// TestAccountFlightNoLeak：跑完 N 个账号（含 skip 路径）后 map 必须为空。
//
// release 与 tryAcquire 未配对时（例如 skip 分支忘了 defer）红。
func TestAccountFlightNoLeak(t *testing.T) {
	f := newAccountFlight()
	for i := int64(0); i < 500; i++ {
		require.True(t, f.tryAcquire(i))
		// 模拟「已经占用 + 再次尝试」的 skip 路径：第二次失败，且**不得**增加条目。
		require.False(t, f.tryAcquire(i))
		f.release(i)
	}
	require.Zero(t, f.inFlight(), "跑完 N 个账号后 len(busy) 必须为 0")

	// 未持有的账号上 release 是无害 no-op（不 panic、不创建条目）。
	f.release(999999)
	require.Zero(t, f.inFlight())

	// nil 接收者同样安全（fail-closed）。
	var nilFlight *accountFlight
	require.False(t, nilFlight.tryAcquire(1))
	nilFlight.release(1)
	require.Zero(t, nilFlight.inFlight())
}

// TestJitterIsSigned：jitter 必须**有符号**——样本里既有负数也有正数。
//
// 只加不减的实现（上一版）会让所有账号的下次到期落在同一个 tick 窗口内 ⇒ 饥饿环
// 的第一步。
func TestJitterIsSigned(t *testing.T) {
	min, max := 0, 0
	for ruleID := int64(1); ruleID <= 40; ruleID++ {
		for accountID := int64(1); accountID <= 25; accountID++ {
			j := jitterSeconds(ruleID, accountID, 300)
			if j < min {
				min = j
			}
			if j > max {
				max = j
			}
		}
	}
	require.Less(t, min, 0, "必须有负抖动（只加不减 ⇒ 饥饿环）")
	require.Greater(t, max, 0, "必须有正抖动")
}

// TestJitterSpanAtLeastTick：span 至少一个 tick（否则抖动被 tick 粒度吃掉）。
//
// interval=60 ⇒ 60/5=12 < 30 ⇒ span 取 30 ⇒ |jitter| <= 30 且有一部分样本
// 接近 ±30。
func TestJitterSpanAtLeastTick(t *testing.T) {
	span := tickSeconds
	maxAbs := 0
	hitBoundary := false
	for accountID := int64(1); accountID <= 2000; accountID++ {
		j := jitterSeconds(1, accountID, 60)
		abs := j
		if abs < 0 {
			abs = -abs
		}
		require.LessOrEqual(t, abs, span, "jitter 不得超过 span")
		if abs > maxAbs {
			maxAbs = abs
		}
		if abs == span {
			hitBoundary = true
		}
	}
	require.True(t, hitBoundary, "span 必须真的被用满（否则它名不副实）")
	require.Greater(t, maxAbs, tickSeconds/2, "抖动被 tick 粒度吃掉了")

	// 大 interval：span = interval/5，必须随之变大。
	big := jitterSeconds(1, 7, 600) // span = 120
	require.LessOrEqual(t, big, 120)
	require.GreaterOrEqual(t, big, -120)
}

// TestJitterNoDivideByZero 是**除零 panic 的回归锚点**：它锁住今天这个形状，
// 让任何人重写 jitterSeconds 时不能把 `x % 0` 带回来。
//
// 历史形态是 `x % (interval_s/5)`：interval_s=4 ⇒ 4/5=0 ⇒ `integer divide by
// zero` ⇒ 落在 worker goroutine 里没人 recover ⇒ **整个进程崩**。这是真事故。
//
// 现在**结构上**不可能除零：模数是 `2*span+1`，而 span 被钳到 ≥ tickSeconds(=30)，
// 所以模数恒 ≥ 61，与 intervalS 取值无关（含 0 与负数）。
//
// 本用例的等式组（下面 :271-281）证明的是：interval < minIntervalS 与
// interval == minIntervalS 的输出**逐位相同**——两步钳位后二者都是 span=30，
// 同一个 span、同一个哈希取模。也就是说 span 下限一行已经覆盖了整段小 interval，
// 历史上那道 `intervalS < minIntervalS` 的钳位**已删除且不需要**（它在函数内不
// 可观测）。这个等式是那个判断的锚，不是某个兜底的观测面。
//
// 真正的非法区间闸在别处：validateProbeRuleFields 拒绝 interval_s <
// ProbeRuleMinIntervalS，迁移还有 CHECK (interval_s >= 60) ⇒ 小于 60 的规则
// 根本建不出来，到不了这里。
func TestJitterNoDivideByZero(t *testing.T) {
	for _, interval := range []int{0, 1, 4, 5, 59, -1, -100} {
		// 不 panic 是第一层证据（panic 会让整个测试进程崩，测试变红）。
		j := jitterSeconds(1, 1, interval)
		require.LessOrEqual(t, j, tickSeconds, "interval=%d 时必须被兜底成有界值", interval)
		require.GreaterOrEqual(t, j, -tickSeconds)
	}

	// → **小 interval 不改变输出**的证据：多个 (rule, account) 采样下，低于下限的
	// interval 与 interval==minIntervalS 的结果必须完全一致（同一个 span、同一个
	// 哈希取模）。这正是「那道 minIntervalS 钳位已删除且不需要」的锚。
	for _, interval := range []int{0, 1, 4, 5, 59, -1, -100} {
		for _, ruleID := range []int64{1, 2, 77} {
			for _, accountID := range []int64{1, 13, 500} {
				require.Equal(t,
					jitterSeconds(ruleID, accountID, minIntervalS),
					jitterSeconds(ruleID, accountID, interval),
					"interval=%d 必须兜底成 minIntervalS=%d（rule=%d account=%d）",
					interval, minIntervalS, ruleID, accountID)
			}
		}
	}

	// 特别是 5 这个「阴险」值：5/5=1 ⇒ 上一版 x%2 虽不崩但 jitter 几乎恒 0。
	require.Equal(t, jitterSeconds(1, 1, minIntervalS), jitterSeconds(1, 1, 5))
}

// TestJitterIsDeterministic：同一 (rule, account, interval) 恒返回同一值
// （跨实例必须一致，否则「同一逻辑探测」的到期时刻会漂）。
func TestJitterIsDeterministic(t *testing.T) {
	for i := 0; i < 100; i++ {
		require.Equal(t, jitterSeconds(7, 11, 120), jitterSeconds(7, 11, 120))
	}
	// 不同 (rule, account) 应大体不同（不是常量输出）。
	seen := make(map[int]struct{})
	for accountID := int64(1); accountID <= 50; accountID++ {
		seen[jitterSeconds(1, accountID, 600)] = struct{}{}
	}
	require.Greater(t, len(seen), 10, "抖动必须真的分散（不是常量）")
}

// TestProbeByteCostByShape：成本只看 prompt 里有没有图片块。
func TestProbeByteCostByShape(t *testing.T) {
	text := domain.ProbeRule{Prompt: "what is 21+0?"}
	require.Equal(t, byteCostText, probeByteCost(text))

	image := domain.ProbeRule{Prompt: `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA"}}]}]}`}
	require.Equal(t, byteCostImage, probeByteCost(image))
}

// TestRuleAccountScopeFromOwner：作用域来自**规则行**，不是来自 ctx。
//
// owner_uid=0 ⇒ 管理面全量；>0 ⇒ 供应商面（本人）。
func TestRuleAccountScopeFromOwner(t *testing.T) {
	platform := ruleAccountScope(0)
	require.False(t, platform.Set, "平台规则 ⇒ 管理面全量")

	supplier := ruleAccountScope(42)
	require.True(t, supplier.Set)
	require.Equal(t, int64(42), supplier.OwnerUID)
}
