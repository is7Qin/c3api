// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 预检决策矩阵（spec 2026-12-12-org-shared-balance §5；入参语义按 spec
// wallet-spendable §5 改成**可花** = 余额 + 未过期授信）：payer 决议 → 402 判定的
// 唯一实现在 guardPipeline，但真值矩阵本身是纯函数（precheckNeedsMultiplier /
// precheckError）——这里穷举两侧边界：
//   - 个人付款且可花不足（≤0）⇒ 402（precheckBalance 时）；可花 > 0 即使余额为 0
//     也放行（授信可花），可花 ≤ 0 即使快照命中（透支 + 授信不抵）也拒；
//   - **search 车道（precheckBalance=false）** 组织拒付也必须 402（S-N2：不得静默
//     退化成扣成员个人余额）；
//   - 免费优先（mult==0）：组织拒付/余额不足都放行；
//   - payerID>0 不参与 402 判定（组织付款用户即使个人余额为负也不拒）。
//
// 为什么值得单测：这段在 HTTP 处理函数里，用真实请求只能覆盖少数格；真值表有
// 9 格且每格都对应一条资金语义（错一格 = 静默扣错人的钱或该收的没判）。

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// 只有靠倍率 0 通过余额预检的请求冻结免费；健康请求和跳过个人预检的 search 仍按收尾倍率。
func TestPayerPersonalPrecheckRepricing(t *testing.T) {
	for _, c := range []struct {
		name              string
		format            domain.RequestFormat
		balance, wantCost int64
	}{
		{"图片_仅限免费", domain.FormatOpenAIImages, 0, 0},
		{"WS_每轮含失败交付", domain.FormatOpenAIResponsesWS, 0, 0},
		{"search_跳过个人预检", domain.FormatOpenAISearch, 0, 123},
		{"正常付费_不冻结倍率", domain.FormatOpenAIImages, 5000, 123},
	} {
		t.Run(c.name, func(t *testing.T) {
			loader := &fakeBalanceLoader{m: map[int64]int64{1: c.balance}, gm: map[int64]int{10: 0}}
			bal := billing.NewBalances(loader, nil)
			require.NoError(t, bal.Reload(t.Context()))
			p := guardProxy(t, 0, 0, 10, true, true, bal)
			p.bill.Resolver = fixedToolPrices{
				"model":                 {Mode: domain.PriceModeToken, InputPerM: new(int64(1_000_000)), PricePerImage: new(int64(123))},
				domain.CodexSearchModel: {Mode: domain.PriceModeCall, PricePerCall: new(int64(123))},
			}
			start := time.Now()
			ctx, rm, level, ok := p.guardPipeline(httptest.NewRecorder(), chatReq("ck-1"), c.format, "r", start, c.format != domain.FormatOpenAISearch)
			require.True(t, ok)
			defer p.inflight.Add(-1)
			defer p.auth.Release(rm.meta, level)

			loader.gm = map[int64]int{10: 10000}
			require.NoError(t, bal.ReloadMultipliers(t.Context()))
			check := func(l *domain.UsageLog) {
				t.Helper()
				p.applyBilling(ctx, logWithCtx(ctx, l), start.UnixNano(), nil)
				require.Equal(t, int64(123), l.RawCost)
				require.Equal(t, c.wantCost, l.Cost)
			}
			if c.format == domain.FormatOpenAIResponsesWS {
				for i, et := range []domain.ErrorType{domain.ErrNone, domain.ErrAbort} {
					rd := &round{base: "r", index: i + 1, StartedAt: start}
					check(withCommit(p.buildRoundLog(rd, 10, 0, "model", "", c.format, http.StatusOK, et, usageTuple{it: 123}), CommitResponseStarted))
				}
				return
			}
			check(p.buildLog("r", 10, 0, "model", "", c.format, http.StatusOK, domain.ErrNone, usageTuple{calls: 1}, start))
		})
	}
}

func TestPrecheckDecisionMatrix(t *testing.T) {
	for _, c := range []struct {
		name       string
		payerID    int64
		payerOK    bool
		precheck   bool
		haveWallet bool  // 快照里是否有该用户钱包条目（缺失 = 安全侧 402）
		spendable  int64 // 可花 = 余额 + 未过期授信（Spec wallet-spendable §5）
		mult       int
		wantReject bool
		why        string
	}{
		{"无组织_健康用户_预检开", 0, true, true, true, 100, 10000, false, "可花充足不判倍率（与今日 && 短路等价）"},
		{"无组织_可花为0_预检开", 0, true, true, true, 0, 10000, true, "可花为 0（余额 0 且无授信）⇒ 402"},
		{"无组织_余额0_授信可花_预检开", 0, true, true, true, 300, 10000, false, "可花 = 余额 0 + 授信 > 0 ⇒ 不 402（只发授信的用户也必须能跑 FEFO）"},
		{"无组织_可花为负_透支且授信不抵_预检开", 0, true, true, true, -50, 10000, true, "负值交叉：透支余额 + 授信仍 ≤ 0 ⇒ 402（负值仍走 <=0 一支）"},
		{"无组织_可花为负_免费组_预检开", 0, true, true, true, -50, 0, false, "K3 免费优先：可花 ≤ 0 但 mult==0 仍放行"},
		{"无组织_快照缺失_预检开", 0, true, true, false, 0, 10000, true, "用户不在快照 = 无可花记录 ⇒ 402（授信分量装载失败保留旧快照，空快照同为缺失 ⇒ 安全侧 402）"},
		{"无组织_免费组_预检开", 0, true, true, false, 0, 0, false, "K3 免费优先：mult==0 无视可花不足"},
		{"无组织_快照缺失_预检关", 0, true, false, false, 0, 10000, false, "search 不预检个人可花"},
		{"组织付款_个人可花为负", 7, true, true, true, -100, 10000, false, "payerID>0 不参与 402 判定"},
		{"组织拒付_预检开", 0, false, true, true, 100, 10000, true, "kill switch/无钱包/额度用尽 ⇒ 402"},
		{"组织拒付_预检关_search车道", 0, false, false, true, 100, 10000, true, "search 也必须拒（不得静默扣个人）"},
		{"组织拒付_免费倍率0", 0, false, false, true, 100, 0, false, "免费优先：组织不可用也不拦免费模型"},
	} {
		t.Run(c.name, func(t *testing.T) {
			need := precheckNeedsMultiplier(c.payerID, c.payerOK, c.precheck, c.haveWallet, c.spendable)
			require.Equal(t, c.wantReject, need && precheckError(c.payerOK, c.mult) != nil, c.why)
		})
	}
}

// TestPrecheckNeedsMultiplierShortCircuit 判据形状逐字：没有组织时
// payerOK=true/payerID=0 走个人分支，不需要判倍率（K13 的零额外调用前提）。
func TestPrecheckNeedsMultiplierShortCircuit(t *testing.T) {
	require.False(t, precheckNeedsMultiplier(0, true, true, true, 1))
	require.False(t, precheckNeedsMultiplier(0, true, false, false, 0))
	require.True(t, precheckNeedsMultiplier(0, true, true, true, 0))
	require.True(t, precheckNeedsMultiplier(0, false, false, false, 0))
	// 可花语义（spec wallet-spendable §5）：预检只认一个派生值——正可花不判倍率
	// （余额 0 + 授信 > 0 这一支由可花承担），负可花仍判。
	require.False(t, precheckNeedsMultiplier(0, true, true, true, 300))
	require.True(t, precheckNeedsMultiplier(0, true, true, true, -50))
}
