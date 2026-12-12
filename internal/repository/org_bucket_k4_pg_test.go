// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// org_bucket_k4_pg_test.go org 车道**桶键**（`payer_id % K = bucket`）的 K>1 真库门禁。
//
// 生产 drain 用 `settleParallelism=4`（drain.go），但 P3 交付的全部 org 真库用例都是
// k=1——k=1 时 `% 1 == 0` 恒真，桶键写错（例如 `= $3 * 0`、`%` 写成别的算子）在全部
// 交付用例上仍然全绿（P3 对抗复验 M7g2 实测）。本用例把 K=4 的语义钉死：
//   - 每个桶**只**结算 `payer_id % 4 == bucket` 的 org 行（不跨桶重复、不越界吞别桶）；
//   - 4 个桶并集 = 全部 org 行（无滞留、无重复标记）；
//   - 每组织恰好被自己的桶扣一次（settled_cost_total 与钱包面只解释自己的行）。
//
// 夹具：造 4 个 `id % 4` 互不相同的组织（各自 1 个成员 + 1 条 org 付款行），
// 逐桶调用**真函数** `SettleOrgBatch(ctx, limit, 4, bucket)`。

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestPGOrgSettleBucketPartitionK4(t *testing.T) {
	f := newPGOrgFunds(t)
	ctx := context.Background()
	// 固定种子日分区（与 newPGOrgFunds 内部 EnsureUsageLogPartitioned 同日）。
	require.NoError(t, f.repos.EnsureUsageLogPartitioned(ctx, cursorSeedTime))

	// 造组织直到覆盖 payid%4 的四个余数（新 clone 库里 id 递增，通常 4 个组织即可，
	// 但**不依赖**起始 id：按实际 id 取首现余数，确保桶映射来自真实 payer_id）。
	type bucketOrg struct {
		orgID  int64
		member *domain.User
	}
	byBucket := map[int64]bucketOrg{}
	for i := 0; len(byBucket) < 4 && i < 12; i++ {
		owner, err := f.repos.CreateUser(ctx, &domain.User{
			Email: fmt.Sprintf("k4-owner-%d@example.com", i), PasswordHash: "x",
			Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		member, err := f.repos.CreateUser(ctx, &domain.User{
			Email: fmt.Sprintf("k4-member-%d@example.com", i), PasswordHash: "x",
			Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		org, err := f.repos.CreateOrganization(ctx, fmt.Sprintf("k4-org-%d", i), owner.ID)
		require.NoError(t, err)
		bucket := org.ID % 4
		if _, dup := byBucket[bucket]; dup {
			continue // 余数重复：不用于本用例（该组织无 org 行 / 无钱包变动）
		}
		_, err = f.repos.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, member.ID})
		require.NoError(t, err)
		byBucket[bucket] = bucketOrg{orgID: org.ID, member: member}
	}
	require.Len(t, byBucket, 4, "必须凑齐 id%4 = 0,1,2,3 的四个组织（新 clone 库 id 递增，正常 4 个即可）")

	// 每个组织一条 org 付款行（cost 100；钱包余额 0 ⇒ 全欠，语义可核对）。
	const cost int64 = 100
	for _, bo := range byBucket {
		l := cursorLog(bo.member.ID, cost)
		kind, payerID := "org", bo.orgID
		l.PayerKind, l.PayerID = &kind, &payerID
		require.NoError(t, f.repos.Usages.InsertBatch(ctx, []*domain.UsageLog{l}))
	}

	// 逐桶结算：每个桶只允许吃自己余数的组织行。
	settled := map[int64][]int64{} // bucket → 被本桶结算的 org id
	for bucket := int64(0); bucket < 4; bucket++ {
		res, err := f.repos.SettleOrgBatch(ctx, 100, 4, int(bucket))
		require.NoError(t, err)
		require.Equal(t, int64(1), res.BatchRows,
			"bucket=%d：只应吃到 payer_id%%4==%d 的那 1 条 org 行（分桶错误会多吃/少吃）", bucket, bucket)
		require.Equal(t, int64(1), res.Marked, "bucket=%d：恰标记 1 行", bucket)
		require.Len(t, res.Wallets, 1, "bucket=%d：恰刷新 1 个组织钱包", bucket)
		require.Equal(t, byBucket[bucket].orgID, res.Wallets[0].OrgID,
			"bucket=%d：结算的组织必须满足 payer_id%%4==bucket", bucket)
		settled[bucket] = append(settled[bucket], res.Wallets[0].OrgID)
	}

	// 并集 = 4 个组织且不重复；每组织恰好被结算一次。
	seen := map[int64]int{}
	for bucket := int64(0); bucket < 4; bucket++ {
		for _, orgID := range settled[bucket] {
			seen[orgID]++
			require.Equal(t, bucket, orgID%4, "org=%d 必须由 bucket=%d 结算（payer_id%%4==bucket）", orgID, bucket)
		}
	}
	require.Len(t, seen, 4, "K=4 桶并集必须恰好吃满 4 个组织的 org 行")
	for orgID, n := range seen {
		require.Equal(t, 1, n, "org=%d 只能被一个桶结算一次（跨桶重复 = 重复扣款）", orgID)
	}

	// 终态：全部 org 行 billed、每钱包结算额恰 own cost、无未结算 org 行残留。
	var unbilled int
	require.NoError(t, f.conn.QueryRow(ctx,
		`SELECT COUNT(*) FROM usage_logs WHERE payer_kind = 'org' AND NOT billed`).Scan(&unbilled))
	require.Zero(t, unbilled, "4 个桶跑完后不得有未结算 org 行（并集必须等于全集）")
	for bucket, bo := range byBucket {
		var billed, sum int64
		require.NoError(t, f.conn.QueryRow(ctx,
			`SELECT COUNT(*), COALESCE(SUM(cost),0) FROM usage_logs
			  WHERE payer_kind = 'org' AND payer_id = $1 AND billed`, bo.orgID).Scan(&billed, &sum))
		require.Equal(t, int64(1), billed, "bucket=%d 的组织行必须被标记", bucket)
		require.Equal(t, cost, sum, "账本金额不被改写")
		w, err := f.repos.GetOrgWallet(ctx, bo.orgID)
		require.NoError(t, err)
		require.Equal(t, cost, w.SettledCostTotal, "bucket=%d 组织只解释自己的行", bucket)
		require.Zero(t, w.Balance)
		require.Equal(t, cost, w.Receivables, "余额 0 ⇒ 全额进应收")
	}
}
