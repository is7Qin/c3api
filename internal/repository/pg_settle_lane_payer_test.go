// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// 结算车道 × payer 契约的行为门（spec 2026-12-12-org-shared-balance §3 K7 /
// §4.6 测试项 2）：用户两车道的 batch 谓词是 `payer_kind IS NULL` **正面白名单**。
// P2 阶段写入面恒写 NULL（组织付款决议属 P3）⇒ org 行不存在，所以本用例手工直插
// org 行造数：它必须被两条车道**都不取**（保持 unbilled、零资金移动），而个人行
// 照常结算（证明断言不是「车道整体不工作」的假绿）。
//
// 变异探针：删掉任一车道的 `AND payer_kind IS NULL` → 本用例必红（org 行被标记 +
// 对应用户余额/临时额度被扣）。EXPLAIN 侧的「加白名单不得改变取批访问路径」差分门在
// billing_settle_explain_internal_test.go。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSettleLanePayerWhitelist 四条未结算行（2 org + 2 个人，分属无 temp / 有 temp
// 两类用户）在两个车道上的归属：org 行恒滞留，个人行各归其车道。
func TestSettleLanePayerWhitelist(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()

	// 用户 A：无 temp 余额 ⇒ Balance 车道候选；用户 B：有 temp 余额 ⇒ FEFO 车道候选。
	userA := seedPGUser(t, repos, "payer-lane-a@example.com")
	userB := seedPGUser(t, repos, "payer-lane-b@example.com")
	require.NoError(t, repos.UpdateUserBalance(ctx, userA.ID, 100000))
	require.NoError(t, repos.UpdateUserBalance(ctx, userB.ID, 100000))
	tempB := seedTempBalance(t, repos, userB.ID, 50000, nil)

	// 各插一条 org 行（否则就是车道候选）+ 一条个人行（车道照常工作的对照）。
	orgA := payerOrgRow(t, userA.ID, "payer-org-balance-lane", 40000)
	orgB := payerOrgRow(t, userB.ID, "payer-org-fefo-lane", 40000)
	seedUnbilled(t, repos, costLogFor(userA.ID, "payer-personal-balance-lane", 40000))
	seedUnbilled(t, repos, costLogFor(userB.ID, "payer-personal-fefo-lane", 40000))

	// 取批面：org 行仍是游标可见（sweep 面按 cost 过滤，与 payer 无关）。
	require.GreaterOrEqual(t, len(fetchAllUnbilled(t, repos)), 4, "四条未结算行都应被取批面看到")

	// —— Balance 车道：只结算 A 的个人行（B 有 temp-active ⇒ 不进 Balance 车道）——
	resBal, err := repos.SettleBalanceBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), resBal.BatchRows, "Balance 车道只取个人行（org 行被 payer_kind IS NULL 白名单挡住）")
	require.False(t, billedOf(t, orgA), "org 行必须保持 unbilled（宁滞留不错扣）")
	require.True(t, billedOf(t, fetchUnbilledID(t, "payer-personal-balance-lane")), "个人行照常结算")

	// —— FEFO 车道：只结算 B 的个人行 ——
	resFefo, err := repos.SettleFefoBatch(ctx, 100, 1, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), resFefo.BatchRows, "FEFO 车道只取个人行（org 行被 payer_kind IS NULL 白名单挡住）")
	require.False(t, billedOf(t, orgB), "org 行必须保持 unbilled（宁滞留不错扣）")
	require.True(t, billedOf(t, fetchUnbilledID(t, "payer-personal-fefo-lane")), "个人行照常结算")

	// 零资金移动（org 行分文未扣）：A 的余额只少了个人行的 40000；B 的 temp 只少了
	// 个人行的 40000，余额未被触碰。
	gotA, err := repos.GetUser(ctx, userA.ID)
	require.NoError(t, err)
	require.Equal(t, int64(60000), gotA.Balance, "A 的余额只被个人行扣减")
	gotB, err := repos.GetUser(ctx, userB.ID)
	require.NoError(t, err)
	require.Equal(t, int64(100000), gotB.Balance, "B 的余额未被触碰（temp 覆盖个人行）")
	require.Equal(t, int64(10000), tempBalanceAmount(t, repos, tempB), "B 的 temp 只被个人行消耗 40000")

	// 零价扫（drain.sweepZeroCost 的唯一实现：FetchUnbilledBatch 取批后只把 cost<=0
	// 的 id 交给 MarkBilledBulk）不碰 cost>0 的 org 行。
	zeroIDs := make([]int64, 0)
	for _, r := range fetchAllUnbilled(t, repos) {
		if r.Cost <= 0 {
			zeroIDs = append(zeroIDs, r.ID)
		}
	}
	require.NoError(t, repos.MarkBilledBulk(ctx, zeroIDs))
	require.False(t, billedOf(t, orgA), "零价扫不得标记 cost>0 的 org 行")
	require.False(t, billedOf(t, orgB), "零价扫不得标记 cost>0 的 org 行")
}
