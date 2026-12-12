// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// settle_org_lock_order_internal_test.go org 结算语句的**锁序形状门**（K7′，P3 真库
// 裁决）：
//
// 权威全序 = `org_wallets → organizations(FOR KEY SHARE) → org_members → users`。
// `settleOrgSQL` 里 organizations 的锁必须由一条**显式** CTE（`org_pre`）在
// `budgeted`（org_members）**之前**取得；只靠 `arrears_log` 的外键会在语句末尾才拿
// organizations（AFTER ROW 触发器），实际序变成 `org_members → organizations`，
// 与 P1 替换写（`organizations → org_members`）构成确定性 ABBA
// （`settle × ReplaceOrgMembers` 40P01，真函数自然并发 50/500）。
// 而同一条 CTE 又必须**依赖 wallet_pre**（org_wallets 先行）——否则
// `credit × settle` 成环（真库复现过）。
//
// 这是文本锚门（不连库）：确定性交错门 `TestPGOrgNoDeadlockSettleReplace` 证明行为，
// 本门负责让「删掉 org_pre / 删掉 budgeted 对它的依赖 / 把它挪到 budgeted 之后」在
// 单测层面立刻变红，而不是等并发用例的调度运气。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOrgSettleSQLLocksOrganizationsBeforeMembers K7′ 形状：org_pre 显式 MATERIALIZED
// FOR KEY SHARE、依赖 wallet_pre、且被 budgeted 依赖。
func TestOrgSettleSQLLocksOrganizationsBeforeMembers(t *testing.T) {
	walletIdx := strings.Index(settleOrgSQL, "wallet_pre AS (")
	orgIdx := strings.Index(settleOrgSQL, "org_pre AS MATERIALIZED")
	budgetIdx := strings.Index(settleOrgSQL, "budgeted AS (")
	require.NotEqual(t, -1, walletIdx, "wallet_pre CTE 缺失（org 车道钱包锁锚）")
	require.NotEqual(t, -1, orgIdx,
		"org_pre CTE 缺失：organizations 必须显式取 FOR KEY SHARE，不能只靠 arrears_log 的外键（语句末尾 ⇒ 与 P1 替换写成环）")
	require.NotEqual(t, -1, budgetIdx, "budgeted CTE 缺失（成员额度累加）")

	// 钱包装载先于组织锚（否则 credit × settle 成环）。
	require.Less(t, walletIdx, orgIdx, "org_pre 必须在 wallet_pre 之后（钱包 → 组织 的序）")
	// 组织锚先于成员行（D1 的修法本体）。
	require.Less(t, orgIdx, budgetIdx, "org_pre 必须在 budgeted 之前（组织 → 成员 的序）")

	// org_pre 的模式与依赖源：KEY SHARE + 从 wallet_pre 派生（保证 wallet 先行）。
	orgCTE := settleOrgSQL[orgIdx:budgetIdx]
	require.Contains(t, orgCTE, "FROM public.organizations")
	require.Contains(t, orgCTE, "FOR KEY SHARE",
		"organizations 锚必须是 FOR KEY SHARE（与改名/禁停的 NO KEY UPDATE 兼容，且不串行化整组织）")
	require.Contains(t, orgCTE, "WHERE o.id IN (SELECT org_id FROM wallet_pre)",
		"org_pre 必须依赖 wallet_pre（否则 org_wallets → organizations 的序不再被结构保证）")

	// budgeted 必须**依赖** org_pre：纯锁序依赖（谓词恒真、不改变行集）。
	budgetCTE := settleOrgSQL[budgetIdx:]
	require.Contains(t, budgetCTE, "FROM org_pre",
		"budgeted 必须引用 org_pre（恒真依赖）——否则优化器可以先做 org_members 再做 organizations，锁序回退")
	require.Contains(t, budgetCTE, "SELECT COUNT(*) FROM org_pre",
		"依赖形态必须是 `(SELECT COUNT(*) FROM org_pre) >= 0`（恒真、不改行集；改成过滤条件会改语义）")
	require.Contains(t, budgetCTE, ">= 0", "恒真依赖：不得写成会筛掉行的条件")
}

// TestOrgSettleSQLBucketKey org 取批的桶键形状：`payer_id % $2 = $3`（K 桶并行的
// 分桶判据唯一来源）。k=1 的用例对桶键写错没有鉴别力（%1 恒真），所以这条与
// K=4 真库用例 TestPGOrgSettleBucketPartitionK4 成对存在。
func TestOrgSettleSQLBucketKey(t *testing.T) {
	require.Contains(t, settleOrgSQL, "AND payer_id % $2 = $3",
		"org 取批桶键必须是 payer_id %% K = bucket（写成 = $3*0 / %→/ 都会让 K 桶并行塌成单桶）")
	require.Contains(t, settleOrgSQL, "AND payer_kind = 'org'",
		"org 车道取批必须有正面白名单 payer_kind = 'org'（K7 冻结形态）")
}
