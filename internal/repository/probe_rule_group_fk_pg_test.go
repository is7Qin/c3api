// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// probe_rule_group_fk_pg_test.go 是 **B2 的行为锚点**（spec §1.1）。
//
// 0007 的 `probe_rules.group_id` 声明了 `REFERENCES public."groups" ("id") ON DELETE SET NULL`。
// 这条用例证明那不是一句注释：分组被**硬删**后，规则必须退化为「该 owner 名下全部账号」，
// 而不是留下一个指向已不存在分组的悬空值。
//
// 为什么这是行为而不是结构问题（复现「探测永不发生」的现场）：
// DueAndMissing 的 group 谓词是
//
//	($N IS NULL OR ($N = 0 AND NOT EXISTS(...)) OR ($N > 0 AND EXISTS(
//	     SELECT 1 FROM account_groups g WHERE g.account_id = a.id AND g.group_id = $N)))
//
// 缺外键时 group_id 保持旧值 ⇒ 走到 `$N > 0` 分支 ⇒ EXISTS 永远为假
// ⇒ **0 个账号入选，且不报任何错**。规则页面上看着一切正常，探测却再也不会发生。
// 有外键时 group_id 变 NULL ⇒ 走 `$N IS NULL` 分支 ⇒ 全部账号入选（约定的退化语义）。
//
// 注意必须硬删：仓库的业务动词 DeleteGroup 是**软删**（SetDeletedAt），软删不触发
// 外键，拿它验证 SET NULL 会得到假绿。与 hardDeleteAccount 同一理由（见夹具文件）。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// hardDeleteGroup 硬删分组，让 ON DELETE SET NULL 生效。
//
// 先把组内账号从 account_groups 里摘掉：account_groups.group_id 对 groups 是
// ON DELETE CASCADE，直接删分组会连带删掉成员行（本身是正确行为），但那条级联会让
// 「规则的 group_id 是否被置空」这件事被成员的消失掩盖。先清成员，再删分组，
// 这样唯一变量就只剩 probe_rules.group_id 一条外键。
func hardDeleteGroup(t *testing.T, groupID int64) {
	t.Helper()
	pool := probeRuleFixturePool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `DELETE FROM public.account_groups WHERE group_id = $1`, groupID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM public."groups" WHERE id = $1`, groupID)
	require.NoError(t, err)
}

// readRuleGroupID 直读 probe_rules.group_id（nil = NULL）。
func readRuleGroupID(t *testing.T, ruleID int64) *int64 {
	t.Helper()
	pool := probeRuleFixturePool(t)
	var got *int64
	err := pool.QueryRow(context.Background(),
		`SELECT group_id FROM public.probe_rules WHERE id = $1`, ruleID).Scan(&got)
	require.NoError(t, err)
	return got
}

// TestProbeRuleGroupHardDeleteDegradesToAllAccounts 是 B2 的锚点。
//
// 变异判别力：
//   - 删掉 0007 里的 probe_rules_group_fk ⇒ 硬删分组时 PG 不报错、group_id 保持旧值
//     ⇒ readRuleGroupID 返回非 nil ⇒ 红；DueAndMissing 返回 0 行 ⇒ 红。
//   - 把 ON DELETE SET NULL 改成默认 NO ACTION ⇒ 硬删分组本身被外键挡住（23503）
//     ⇒ hardDeleteGroup 里 require.NoError 直接红。
func TestProbeRuleGroupHardDeleteDegradesToAllAccounts(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)

	// 三个账号：两个在 g1，一个不在任何分组。
	// 规则最初限定 g1 ⇒ 只有前两个入选；g1 被硬删后 ⇒ 三个全部入选。
	inGroupA := seedPGAccount(t, repos, tpl.ID, "in-a")
	inGroupB := seedPGAccount(t, repos, tpl.ID, "in-b")
	outside := seedPGAccount(t, repos, tpl.ID, "outside")

	g := seedPGGroup(t, repos, "g1")
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, inGroupA.ID, []int64{g.ID}))
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, inGroupB.ID, []int64{g.ID}))

	rule := seedProbeRule(t, repos, "r-g", &g.ID)
	require.NotNil(t, readRuleGroupID(t, rule.ID), "前提：规则确实绑在分组上")

	now := time.Now()
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, &g.ID, domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 2, "分组内 2 个账号入选（第三个不在分组）")

	// —— 关键动作：硬删分组 ——
	hardDeleteGroup(t, g.ID)

	got := readRuleGroupID(t, rule.ID)
	require.Nil(t, got,
		"B2：分组硬删后 probe_rules.group_id 必须被置 NULL（ON DELETE SET NULL）。"+
			"若仍是非 nil，说明 0007 缺 probe_rules_group_fk —— 规则会静默命中零个账号、探测永不发生")

	// 退化语义：groupID 传 nil（=「全部账号」），三个账号都应入选。
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, nil, domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 3,
		"B2 退化：分组没了 ⇒ 规则退化为「该 owner 名下全部账号」（3 个），而不是零个")

	seen := make(map[int64]bool, len(rows))
	for _, row := range rows {
		seen[row.AccountID] = true
	}
	for _, acc := range []*domain.Account{inGroupA, inGroupB, outside} {
		require.True(t, seen[acc.ID], "账号 %s 必须在退化后的候选集里", acc.Name)
	}

	// 反向锚点：如果调用方仍拿着**旧** group_id 去查（模拟「没有外键、值没被置空」
	// 的那条路径），结果必须是 0 行 —— 这正是缺外键时生产会静默发生的事。
	// 把它钉住，是为了让「为什么必须置空」在测试里可读，而不是只靠注释。
	staleRows, err := repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, &g.ID, domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Empty(t, staleRows,
		"拿着已删分组的旧 id 查询 ⇒ 0 行（这就是缺外键时的静默失败现场，必须靠 SET NULL 避免）")
}
