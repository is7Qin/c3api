// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 组织对账恒等式（spec 2026-12-12-org-shared-balance §7.3，P5）的**纯函数**锚。
//
// 真实链路的证据在 repository/service 的 PG 用例（造 credit/settle/arrears/write_off/
// transfer 各一笔后 delta==0、DROP usage_logs 过期分区后不变）；本文件只钉恒等式本身的
// 代数：expected = I − O − W + R + WO、delta = settled − expected、ok = delta == 0，
// 以及「任何一面写错符号/漏项」都必然让 delta != 0（mutation 探针的可判定性）。

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReconcileOrgWalletIdentity(t *testing.T) {
	t.Run("零流水零余额：恒等式成立", func(t *testing.T) {
		r := ReconcileOrgWallet(OrgWalletFacts{})
		require.Equal(t, int64(0), r.Expected)
		require.Equal(t, int64(0), r.Delta)
		require.True(t, r.OK)
	})

	t.Run("充值 100 + 结算 150（应收 50）：expected = 100 − 0 − 0 + 50 + 0", func(t *testing.T) {
		// 结算把 balance 扣到 0、receivables 记 50、settled_cost_total 累计 150。
		r := ReconcileOrgWallet(OrgWalletFacts{
			Credits: 100, Balance: 0, Receivables: 50, SettledCostTotal: 150,
		})
		require.Equal(t, int64(150), r.Expected)
		require.Equal(t, int64(0), r.Delta)
		require.True(t, r.OK)
		require.Equal(t, int64(150), r.SettledCostTotal)
	})

	t.Run("全五类资金面各一笔：恒等式仍成立", func(t *testing.T) {
		// I=150（admin_credit 100 + transfer_in 50）、O=15（admin_debit 5 + transfer_out 10）、
		// WO=20、W=5、R=0、settled=150 —— 与 PG 用例的期望值同源（见
		// internal/repository/org_reports_pg_test.go 的 TestPGOrgReconciliationIdentity）。
		r := ReconcileOrgWallet(OrgWalletFacts{
			Credits: 150, Debits: 15, WriteOffs: 20,
			Balance: 5, Receivables: 0, SettledCostTotal: 150,
		})
		require.Equal(t, int64(150), r.Expected, "expected = 150 − 15 − 5 + 0 + 20")
		require.Equal(t, int64(0), r.Delta)
		require.True(t, r.OK)
	})

	t.Run("余额被绕过流水直接改动：delta != 0（且符号可解释）", func(t *testing.T) {
		// 结算累计 150，但钱包余额被手工 +1：expected 减 1 ⇒ delta = +1。
		r := ReconcileOrgWallet(OrgWalletFacts{
			Credits: 150, Debits: 15, WriteOffs: 20,
			Balance: 6, Receivables: 0, SettledCostTotal: 150,
		})
		require.Equal(t, int64(149), r.Expected)
		require.Equal(t, int64(1), r.Delta)
		require.False(t, r.OK)
	})

	t.Run("四个面各自移 1 分都必须被 delta 抓住", func(t *testing.T) {
		base := OrgWalletFacts{Credits: 150, Debits: 15, WriteOffs: 20, Balance: 5, Receivables: 0, SettledCostTotal: 150}
		require.True(t, ReconcileOrgWallet(base).OK)
		// 每个面 ±1：只要不动 settled_cost_total，delta 就必须等于该面的偏移量（符号随面）。
		cases := []struct {
			name   string
			mutate func(*OrgWalletFacts)
			want   int64
		}{
			{"credits+1", func(f *OrgWalletFacts) { f.Credits++ }, -1},
			{"debits+1", func(f *OrgWalletFacts) { f.Debits++ }, +1},
			{"write_offs+1", func(f *OrgWalletFacts) { f.WriteOffs++ }, -1},
			{"balance+1", func(f *OrgWalletFacts) { f.Balance++ }, +1},
			{"receivables+1", func(f *OrgWalletFacts) { f.Receivables++ }, -1},
			{"settled+1", func(f *OrgWalletFacts) { f.SettledCostTotal++ }, +1},
		}
		for _, tc := range cases {
			f := base
			tc.mutate(&f)
			r := ReconcileOrgWallet(f)
			require.Equal(t, tc.want, r.Delta, "%s：delta 必须等于该面的偏移（恒等式对该面敏感）", tc.name)
			require.False(t, r.OK, "%s：任一非零 delta 都必须 ok=false", tc.name)
		}
	})

	t.Run("r1 的错误符号会在这里先红（Σcredits − Σdebits − (W+R) == Σusage 是错的）", func(t *testing.T) {
		// r1 的判据漏掉 WO 且把 R 当扣减：充 100 / 结算 150 时给出 50 ≠ 150（偏差 2R + WO）。
		f := OrgWalletFacts{Credits: 100, Balance: 0, Receivables: 50, SettledCostTotal: 150}
		r := ReconcileOrgWallet(f)
		oldR1 := f.SettledCostTotal - (f.Credits - f.Debits - (f.Balance + f.Receivables))
		require.NotEqual(t, int64(0), oldR1, "r1 判据在应收不为 0 时必然给出非零偏差（说明它不是同一恒等式）")
		require.True(t, r.OK, "R4 恒等式（+receivables +write_offs）才是零偏差")
	})
}

func TestSummarizeOrgUsage(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	got, err := SummarizeOrgUsage([]OrgUsageDay{
		{Day: day, OrgUsageMeasures: OrgUsageMeasures{Requests: 2, Errors: 1, InputTokens: 100, OutputTokens: 50, TotalTokens: 150, Cost: 7}},
		{Day: day.AddDate(0, 0, 1), OrgUsageMeasures: OrgUsageMeasures{Requests: 3, InputTokens: 200, OutputTokens: 60, TotalTokens: 260, Cost: 11}},
	})
	require.NoError(t, err)
	require.Equal(t, int64(5), got.Requests)
	require.Equal(t, int64(1), got.Errors)
	require.Equal(t, int64(300), got.InputTokens)
	require.Equal(t, int64(110), got.OutputTokens)
	require.Equal(t, int64(410), got.TotalTokens)
	require.Equal(t, int64(18), got.Cost)

	// 空日报表：全零（空数据按空数据渲染，K18）。
	got, err = SummarizeOrgUsage(nil)
	require.NoError(t, err)
	require.Zero(t, got)
}

func TestSummarizeOrgUsageOverflow(t *testing.T) {
	day := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	got, err := SummarizeOrgUsage([]OrgUsageDay{
		{Day: day, OrgUsageMeasures: OrgUsageMeasures{Requests: 2, Cost: math.MaxInt64}},
		{Day: day.AddDate(0, 0, 1), OrgUsageMeasures: OrgUsageMeasures{Cost: 1}},
	})
	require.ErrorIs(t, err, errUsageOverflow)
	require.Zero(t, got, "窗口溢出不得返回部分结果")
}

func TestOrgUsageMeasuresAddBounds(t *testing.T) {
	for _, field := range []struct {
		name string
		one  func(int64) OrgUsageMeasures
	}{
		{"requests", func(n int64) OrgUsageMeasures { return OrgUsageMeasures{Requests: n} }},
		{"errors", func(n int64) OrgUsageMeasures { return OrgUsageMeasures{Errors: n} }},
		{"input", func(n int64) OrgUsageMeasures { return OrgUsageMeasures{InputTokens: n} }},
		{"output", func(n int64) OrgUsageMeasures { return OrgUsageMeasures{OutputTokens: n} }},
		{"total", func(n int64) OrgUsageMeasures { return OrgUsageMeasures{TotalTokens: n} }},
		{"cost", func(n int64) OrgUsageMeasures { return OrgUsageMeasures{Cost: n} }},
	} {
		for _, tc := range []struct {
			name        string
			bound, step int64
		}{{"upper", math.MaxInt64, 1}, {"lower", math.MinInt64, -1}} {
			t.Run(field.name+"/"+tc.name, func(t *testing.T) {
				m := field.one(tc.bound - tc.step)
				require.NoError(t, m.Add(field.one(tc.step)))
				require.Equal(t, field.one(tc.bound), m)

				before := m
				err := m.Add(field.one(tc.step))
				require.ErrorIs(t, err, errUsageOverflow)
				require.NotContains(t, err.Error(), "supplier")
				require.NotContains(t, err.Error(), "92233720368547758")
				require.Equal(t, before, m)

				// 只有这一列越界；其余可表示的列也不能部分更新。
				err = m.Add(OrgUsageMeasures{Requests: tc.step, Errors: tc.step, InputTokens: tc.step,
					OutputTokens: tc.step, TotalTokens: tc.step, Cost: tc.step})
				require.ErrorIs(t, err, errUsageOverflow)
				require.Equal(t, before, m)
			})
		}
	}
}

// TestOrgUsageMeasuresAdd 测量列累加是读时折算的唯一实现（日桶/模型桶/分组桶
// 共用）：逐项相加，无隐藏的「平均」或「覆盖」语义。
func TestOrgUsageMeasuresAdd(t *testing.T) {
	m := OrgUsageMeasures{Requests: 1, Errors: 1, InputTokens: 10, OutputTokens: 2, TotalTokens: 12, Cost: 100}
	require.NoError(t, m.Add(OrgUsageMeasures{Requests: 2, Errors: 3, InputTokens: 20, OutputTokens: 4, TotalTokens: 24, Cost: 300}))
	require.Equal(t, OrgUsageMeasures{Requests: 3, Errors: 4, InputTokens: 30, OutputTokens: 6, TotalTokens: 36, Cost: 400}, m)
}
