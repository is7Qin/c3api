// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
)

// 低余额用户级并发钳制的阈值（$10 → 毫分）。
const lowBalThresholdMilli = 1_000_000

// TestCapLowBalanceUserConc capLowBalanceUserConc 全域表驱动：
// cur==0（不限）与大原上限 → cap；0<cur<=cap → 取 min（维持原值）。
func TestCapLowBalanceUserConc(t *testing.T) {
	for _, c := range []struct {
		cur, cap, want int
	}{
		{0, 5, 5},  // 不限 → 钳为 cap
		{3, 5, 3},  // 原上限小于 cap → 取 min（不放大）
		{5, 5, 5},  // 等于 cap → 不变
		{10, 5, 5}, // 大于 cap → 钳为 cap
	} {
		require.Equal(t, c.want, capLowBalanceUserConc(c.cur, c.cap), "cur=%d cap=%d", c.cur, c.cap)
	}
}

// TestCapLowBalanceUserConcZeroAlloc 热路径红线：纯函数与融合判定表达式零分配。
func TestCapLowBalanceUserConcZeroAlloc(t *testing.T) {
	require.Zero(t, testing.AllocsPerRun(1000, func() { _ = capLowBalanceUserConc(10, 5) }))
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		bal, ok := int64(500_000), true
		cur := 10
		if ok && bal < lowBalThresholdMilli {
			cur = capLowBalanceUserConc(cur, 5)
		}
		_ = cur
	}))
}

// lowBalGateProxy 构造「真实门禁 + 假余额」的最小代理（guardPipeline/基准共用）：
// 计费开（余额预检 + 钳制生效）、无额度、单用户单 key（user 级门禁）。
// UsageCapture 关 → 拒绝路径 recordRejected 短路（不落明细，无需 errlog）。
func lowBalGateProxy(tb testing.TB, capConc int, thresholdMilli, balanceMilli int64, userMaxConc int) *Proxy {
	return guardProxy(tb, capConc, thresholdMilli, userMaxConc, true, true, reloadBalances(tb, map[int64]int64{1: balanceMilli}))
}

// lowBalGateProxyCredit 同 lowBalGateProxy，但钱包带**未过期授信**分量（可花 =
// balance + credit）。W4/W5：预检与低余额钳制同读这个派生值（spec wallet-spendable §5）。
func lowBalGateProxyCredit(tb testing.TB, capConc int, thresholdMilli, balanceMilli, creditMilli int64, userMaxConc int) *Proxy {
	return guardProxy(tb, capConc, thresholdMilli, userMaxConc, true, true,
		reloadWalletsWithCredit(tb, balanceMilli, creditMilli))
}

// reloadWalletsWithCredit 构造并首刷「余额 + 授信」两分量的钱包快照。
func reloadWalletsWithCredit(tb testing.TB, balanceMilli, creditMilli int64) *billing.Balances {
	tb.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{
		m:      map[int64]int64{1: balanceMilli},
		credit: map[int64]int64{1: creditMilli},
	}, nil)
	require.NoError(tb, bal.Reload(context.Background()))
	return bal
}

// reloadBalances 构造并首刷余额快照（空表 = 用户无快照条目）。
func reloadBalances(tb testing.TB, m map[int64]int64) *billing.Balances {
	tb.Helper()
	bal := billing.NewBalances(fakeBalanceLoader{m: m}, nil)
	require.NoError(tb, bal.Reload(context.Background()))
	return bal
}

// guardProxy 低余额钳制夹具（真实门禁 + 假余额）：billingCapture 控 BillingCapture
// 开关；withBill=false → bill=nil（计费钩子未装配）。
func guardProxy(tb testing.TB, capConc int, thresholdMilli int64, userMaxConc int, billingCapture, withBill bool, bal *billing.Balances) *Proxy {
	tb.Helper()
	meta := activeKey(1, 1, 10)
	meta.UserMaxConc = userMaxConc
	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{"ck-1": meta}}, noopUserLoader{}, nil, nil, true)
	require.NoError(tb, auth.Reload(context.Background()))
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour,
	}, noopLogStore{}, nil)
	cfg := Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout: 5 * time.Second, UpstreamStreamTimeout: 30 * time.Second,
		BillingCapture:    billingCapture,
		LowBalanceConcCap: capConc, LowBalanceConcThresholdMilli: thresholdMilli,
	}
	var bill *BillingHooks
	if withBill {
		bill = &BillingHooks{Balances: bal}
	}
	return New(cfg, nil, rec, nil, auth, nil, bill, nil, Deps{})
}

// guardOnce 单次 guardPipeline（真实门禁入口，precheckBalance=true）：返回写出
// 状态码、响应体、已 acquire 层级、是否放行。放行者占用门禁槽，调用方须随后 Release。
func guardOnce(t *testing.T, p *Proxy) (int, string, int, bool) {
	return guardOncePre(t, p, true)
}

// guardOncePre 同 guardOnce，precheckBalance 可配（快照缺失场景关预检避免 402）。
func guardOncePre(t *testing.T, p *Proxy, precheck bool) (int, string, int, bool) {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
	req.Header.Set("Authorization", "Bearer ck-1")
	_, _, level, ok := p.guardPipeline(w, req, domain.FormatOpenAIChat, "r", time.Now(), precheck)
	return w.Code, w.Body.String(), level, ok
}

// acquireN 连续 hold 次 guardPipeline（precheckBalance=true）全部须放行，返回已 acquire 层级。
func acquireN(t *testing.T, p *Proxy, hold int) []int {
	return acquireNPre(t, p, hold, true)
}

// acquireNPre 同 acquireN，precheckBalance 可配。
func acquireNPre(t *testing.T, p *Proxy, hold int, precheck bool) []int {
	t.Helper()
	levels := make([]int, 0, hold)
	for i := range hold {
		code, body, level, ok := guardOncePre(t, p, precheck)
		require.True(t, ok, "第 %d 个并发须放行（code=%d body=%s）", i+1, code, body)
		levels = append(levels, level)
	}
	return levels
}

func releaseAll(p *Proxy, levels []int) {
	for _, lv := range levels {
		p.auth.Release(activeKey(1, 1, 10), lv)
	}
}

// TestGuardPipelineLowBalanceCapsUserConcurrency 低余额钳制端到端（A3，真实 gate
// + 假 balances）：余额 $5（<$10）且 UserMaxConc ∈ {0,10} → 有效上限 5，第 5 个
// 放行、第 6 个 429；余额 $20（≥$10）且 UserMaxConc=2 → 原上限生效，第 3 个 429；
// 余额 $20 且 UserMaxConc=0（不限）→ 不受钳（第 4 个仍放行）。
func TestGuardPipelineLowBalanceCapsUserConcurrency(t *testing.T) {
	const low = 500_000    // $5（毫分）
	const high = 2_000_000 // $20
	cases := []struct {
		name   string
		bal    int64
		umc    int  // 原 UserMaxConc
		cap    int  // LowBalanceConcCap
		hold   int  // 先占满的并发数（须全部放行）
		reject bool // hold+1 个是否须 429
	}{
		{"低余额 $5 原上限 10 → 钳为 5", low, 10, 5, 5, true},
		{"低余额 $5 原上限不限(0) → 钳为 5", low, 0, 5, 5, true},
		{"余额 $20 原上限 2 → 第 3 个 429", high, 2, 5, 2, true},
		{"余额 $20 原上限不限(0) → 不受钳", high, 0, 5, 3, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := lowBalGateProxy(t, c.cap, lowBalThresholdMilli, c.bal, c.umc)
			levels := acquireN(t, p, c.hold)
			code, body, level, ok := guardOnce(t, p)
			if c.reject {
				require.False(t, ok, "第 %d 个并发必须拒绝", c.hold+1)
				require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
				require.Contains(t, body, "concurrency limit exceeded")
			} else {
				require.True(t, ok, "不限并发不得拒绝（code=%d body=%s）", code, body)
				levels = append(levels, level)
			}
			releaseAll(p, levels)
		})
	}
}

// TestGuardPipelineLowBalanceDisabledIdentical cap=0（关闭）逐位等价现状（A4）：
// 低余额不钳制——原上限（2）照常生效，第 3 个 429；原上限不限（0）照常不限。
func TestGuardPipelineLowBalanceDisabledIdentical(t *testing.T) {
	const low = 500_000 // $5（即便低余额也不钳，因 cap=0）
	t.Run("cap=0 低余额 原上限 2 → 第 3 个 429", func(t *testing.T) {
		p := lowBalGateProxy(t, 0, lowBalThresholdMilli, low, 2)
		levels := acquireN(t, p, 2)
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "第 3 个须 429")
		require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
		releaseAll(p, levels)
	})
	t.Run("cap=0 低余额 原上限不限 → 不受钳", func(t *testing.T) {
		p := lowBalGateProxy(t, 0, lowBalThresholdMilli, low, 0)
		levels := acquireN(t, p, 3) // 不限并发：3 个全放行
		releaseAll(p, levels)
	})
}

// TestGuardPipelineLowBalanceNoClampWhenUnavailable A5：cap>0 但钳制不可判定 / 未
// 启用 → 均不钳（用户上限不被改小，行为 = 原上限）。原上限 10 > cap 5：不钳时第 6
// 个仍放行（若被钳则第 6 个 429）。
func TestGuardPipelineLowBalanceNoClampWhenUnavailable(t *testing.T) {
	const cap = 5
	const umc = 10 // 原上限 > cap（钳与否可区分）
	t.Run("余额快照缺失", func(t *testing.T) {
		// 空快照表 → BalanceOf(1) = (0,false)；关预检避免 402（search 路径语义）。
		p := guardProxy(t, cap, lowBalThresholdMilli, umc, true, true, reloadBalances(t, map[int64]int64{}))
		levels := acquireNPre(t, p, 6, false) // 未钳：原上限 10 → 6 个全放行
		releaseAll(p, levels)
	})
	t.Run("BillingCapture=false", func(t *testing.T) {
		p := guardProxy(t, cap, lowBalThresholdMilli, umc, false, true, reloadBalances(t, map[int64]int64{1: 500_000 /* $5 低余额 */}))
		levels := acquireN(t, p, 6)
		releaseAll(p, levels)
	})
	t.Run("bill=nil", func(t *testing.T) {
		p := guardProxy(t, cap, lowBalThresholdMilli, umc, true, false, nil)
		levels := acquireN(t, p, 6)
		releaseAll(p, levels)
	})
}

// TestGuardPipelineLowBalanceThresholdBoundary 阈值等值边界：余额严格小于阈值才
// 钳——bal == thresholdMilli 不钳；bal == thresholdMilli-1 钳。
func TestGuardPipelineLowBalanceThresholdBoundary(t *testing.T) {
	const cap = 5
	const umc = 10 // 原上限 > cap（钳与否可区分）
	const th = lowBalThresholdMilli
	t.Run("bal==threshold 不钳", func(t *testing.T) {
		p := lowBalGateProxy(t, cap, th, th, umc)
		levels := acquireN(t, p, 6) // 未钳：原上限 10 → 6 个全放行
		releaseAll(p, levels)
	})
	t.Run("bal==threshold-1 钳为 5", func(t *testing.T) {
		p := lowBalGateProxy(t, cap, th, th-1, umc)
		levels := acquireN(t, p, 5) // 钳为 5：第 5 个放行
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "第 6 个并发必须 429（钳为 5）")
		require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
		releaseAll(p, levels)
	})
}

// TestGuardPipelineLowBalanceSpendableClamp W5：低余额钳制读**可花**（余额 + 未过期
// 授信，spec wallet-spendable §5）——账上有授信的用户不是没钱用户，不被钳制；只有
// `spendable < threshold` 才钳（含可花为负的交叉情形）。原上限 10 > cap 5：钳与否
// 可区分（未钳 ⇒ 6 个全放行；钳 ⇒ 第 6 个 429）。
func TestGuardPipelineLowBalanceSpendableClamp(t *testing.T) {
	const cap = 5
	const umc = 10
	const th = lowBalThresholdMilli

	t.Run("余额 0 + 授信 > 0（可花 ≥ 阈值）→ 不钳", func(t *testing.T) {
		// 余额 0（旧判据会钳），授信 $20 ⇒ 可花 $20 ≥ $10 ⇒ 不钳：原上限 10 → 6 个全放行。
		p := lowBalGateProxyCredit(t, cap, th, 0, 2_000_000, umc)
		levels := acquireN(t, p, 6)
		releaseAll(p, levels)
	})
	t.Run("余额 0 + 授信 > 0 但可花 < 阈值 → 钳为 5", func(t *testing.T) {
		// 可花 = 0 + $5 < $10 ⇒ 仍钳（授信不足以越过阈值）；且可花 > 0 ⇒ 预检不 402。
		p := lowBalGateProxyCredit(t, cap, th, 0, 500_000, umc)
		levels := acquireN(t, p, 5)
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "第 6 个并发必须 429（钳为 5）")
		require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
		require.Contains(t, body, "concurrency limit exceeded")
		releaseAll(p, levels)
	})
	t.Run("可花 == 阈值 不钳", func(t *testing.T) {
		p := lowBalGateProxyCredit(t, cap, th, 0, th, umc)
		levels := acquireN(t, p, 6) // 未钳：原上限 10 → 6 个全放行
		releaseAll(p, levels)
	})
	t.Run("可花 == 阈值-1 钳为 5", func(t *testing.T) {
		p := lowBalGateProxyCredit(t, cap, th, 0, th-1, umc)
		levels := acquireN(t, p, 5)
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "第 6 个并发必须 429（钳为 5）")
		require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
		releaseAll(p, levels)
	})
	t.Run("负值交叉：透支余额 + 授信不抵（可花 < 0）→ 仍钳", func(t *testing.T) {
		// balance = -$15、credit = $5 ⇒ 可花 = -$10（可花 ≤ 0）。预检关（search 车道
		// 语义）避开 402，单看钳制本身：可花 < 阈值 ⇒ 钳为 5。
		p := lowBalGateProxyCredit(t, cap, th, -1_500_000, 500_000, umc)
		levels := acquireNPre(t, p, 5, false)
		code, body, _, ok := guardOncePre(t, p, false)
		require.False(t, ok, "第 6 个并发必须 429（钳为 5）")
		require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
		releaseAll(p, levels)
	})
	t.Run("cap=0（关闭）时授信不改变原上限", func(t *testing.T) {
		// capConc==0 语义不变：有授信不放大原上限（原上限 2 → 第 3 个 429），也不钳。
		p := lowBalGateProxyCredit(t, 0, th, 0, 2_000_000, 2)
		levels := acquireN(t, p, 2)
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "第 3 个须 429（原上限 2）")
		require.Equal(t, http.StatusTooManyRequests, code, "body=%s", body)
		releaseAll(p, levels)
	})
}

// TestGuardPipelineSpendablePrecheck W4 的端到端面：预检读可花（余额 + 未过期授信）
// ——余额 0 + 授信 > 0 ⇒ 不 402；可花 == 0 / < 0 ⇒ 402。逐格细节在
// TestPrecheckDecisionMatrix（纯函数），这条钉住 guardPipeline 真的把可花喂给判据。
func TestGuardPipelineSpendablePrecheck(t *testing.T) {
	const th = lowBalThresholdMilli
	t.Run("余额 0 + 授信 > 0 → 放行（不 402）", func(t *testing.T) {
		p := lowBalGateProxyCredit(t, 0, th, 0, 300_000, 0)
		code, body, level, ok := guardOnce(t, p)
		require.True(t, ok, "可花 = 0 + $0.3 > 0 ⇒ 不 402（code=%d body=%s）", code, body)
		p.auth.Release(activeKey(1, 1, 10), level)
	})
	t.Run("可花 == 0（余额 0 且无授信）→ 402", func(t *testing.T) {
		p := lowBalGateProxyCredit(t, 0, th, 0, 0, 0)
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "可花 = 0 ⇒ 402")
		require.Equal(t, http.StatusPaymentRequired, code, "body=%s", body)
	})
	t.Run("可花 < 0（透支且授信不抵）→ 402", func(t *testing.T) {
		p := lowBalGateProxyCredit(t, 0, th, -1_500_000, 500_000, 0) // 可花 = -$10
		code, body, _, ok := guardOnce(t, p)
		require.False(t, ok, "可花 = -$10 ≤ 0 ⇒ 402")
		require.Equal(t, http.StatusPaymentRequired, code, "body=%s", body)
	})
}

// TestGuardPipelineLowBalanceAllocsParity cap_on 与 cap_off 每轮分配必须相等
// （delta==0）：cap>0 只新增 1 次整数比较，热路径零新增分配。有授信用户（可花 ≥
// 阈值、不钳）走的是同一条热路径，分配也必须与 cap_off 相等。
func TestGuardPipelineLowBalanceAllocsParity(t *testing.T) {
	measure := func(p *Proxy) float64 {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o"}`))
		req.Header.Set("Authorization", "Bearer ck-1")
		var failed bool
		allocs := testing.AllocsPerRun(200, func() {
			_, rm, level, ok := p.guardPipeline(w, req, domain.FormatOpenAIChat, "r", time.Now(), true)
			if !ok {
				failed = true
				return
			}
			p.auth.Release(rm.meta, level) // 复位门禁槽（每轮成功）
		})
		require.False(t, failed, "guardPipeline 必须保持可准入（夹具/上限配置错误）")
		return allocs
	}
	off := measure(lowBalGateProxy(t, 0, lowBalThresholdMilli, 500_000, 10)) // cap_off（低余额但不钳）
	on := measure(lowBalGateProxy(t, 5, lowBalThresholdMilli, 500_000, 10))  // cap_on（低余额钳为 5）
	require.Equal(t, off, on, "cap_on 与 cap_off AllocsPerRun 必须相等（delta==0）")
	credit := measure(lowBalGateProxyCredit(t, 5, lowBalThresholdMilli, 0, 2_000_000, 10)) // 有授信不钳
	require.Equal(t, off, credit, "有授信用户（可花 ≥ 阈值）与 cap_off AllocsPerRun 必须相等")
}
