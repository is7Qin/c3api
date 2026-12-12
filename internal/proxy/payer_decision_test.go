// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 预检决策矩阵（spec 2026-12-12-org-shared-balance §5）：payer 决议 → 402 判定的
// 唯一实现在 guardPipeline，但真值矩阵本身是纯函数（precheckNeedsMultiplier /
// precheckRejects）——这里穷举两侧边界：
//   - 个人付款且余额不足 ⇒ 402（precheckBalance 时）；
//   - **search 车道（precheckBalance=false）** 组织拒付也必须 402（S-N2：不得静默
//     退化成扣成员个人余额）；
//   - 免费优先（mult==0）：组织拒付/余额不足都放行；
//   - payerID>0 不参与 402 判定（组织付款用户即使个人余额为负也不拒）。
//
// 为什么值得单测：这段在 HTTP 处理函数里，用真实请求只能覆盖少数格；真值表有
// 9 格且每格都对应一条资金语义（错一格 = 静默扣错人的钱或该收的没判）。

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrecheckDecisionMatrix(t *testing.T) {
	for _, c := range []struct {
		name       string
		payerID    int64
		payerOK    bool
		precheck   bool
		haveBal    bool
		bal        int64
		mult       int
		wantReject bool
		why        string
	}{
		{"无组织_健康用户_预检开", 0, true, true, true, 100, 10000, false, "余额充足不判倍率（与今日 && 短路等价）"},
		{"无组织_余额为0_预检开", 0, true, true, true, 0, 10000, true, "个人余额不足 ⇒ 402"},
		{"无组织_快照缺失_预检开", 0, true, true, false, 0, 10000, true, "用户不在快照 = 无余额记录 ⇒ 402"},
		{"无组织_免费组_预检开", 0, true, true, false, 0, 0, false, "K3 免费优先：mult==0 无视余额不足"},
		{"无组织_快照缺失_预检关", 0, true, false, false, 0, 10000, false, "search 不预检个人余额"},
		{"组织付款_个人余额为负", 7, true, true, true, -100, 10000, false, "payerID>0 不参与 402 判定"},
		{"组织拒付_预检开", 0, false, true, true, 100, 10000, true, "kill switch/无钱包/额度用尽 ⇒ 402"},
		{"组织拒付_预检关_search车道", 0, false, false, true, 100, 10000, true, "search 也必须拒（不得静默扣个人）"},
		{"组织拒付_免费倍率0", 0, false, false, true, 100, 0, false, "免费优先：组织不可用也不拦免费模型"},
	} {
		t.Run(c.name, func(t *testing.T) {
			need := precheckNeedsMultiplier(c.payerID, c.payerOK, c.precheck, c.haveBal, c.bal)
			require.Equal(t, c.wantReject, precheckRejects(need, c.mult), c.why)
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
}
