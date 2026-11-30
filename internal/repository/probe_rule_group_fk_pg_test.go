// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// probe_rule_group_fk_pg_test.go 验 **0007 的外键契约仍然存在**：`probe_rules.group_id`
// 声明 `REFERENCES public."groups" ("id") ON DELETE SET NULL`，硬删分组后该列被置 NULL。
//
// 与 probe_rule_group_soft_delete_pg_test.go（软删 ⇒ 选择器命中 0）成对，但**判据完全
// 不同**：本文件只验外键这一件事。0008 之后代码不再读写 group_id（既有值已回填进
// targets.groups），所以这里用**裸 SQL 把死列设回去**，再硬删分组看外键是否仍然兑现。
//
// 为什么还要留着这条：列是「expand-only 保留到后续 *_contract 迁移」的死列，谁都
// 不会再写它；但如果外键在某个迁移里被顺手删掉，down 链与 adopt 的 catalog 断言之外
// **没有任何东西**会告诉你——而它仍是「分组被硬删时不要留悬空引用」这条约定的唯一
// 物理保证（后续 contract 迁移据此才敢删列）。
//
// ⚠ 必须硬删：仓库的业务动词 DeleteGroup 是**软删**（SetDeletedAt），软删不触发外键，
// 拿它验证 SET NULL 会得到假绿。与 hardDeleteAccount 同一理由（见夹具文件）。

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

// setRuleGroupID 用**裸 SQL** 把死列 group_id 设回去（夹具写面：业务代码已不再写它）。
func setRuleGroupID(t *testing.T, ruleID, groupID int64) {
	t.Helper()
	pool := probeRuleFixturePool(t)
	_, err := pool.Exec(context.Background(),
		`UPDATE public.probe_rules SET group_id = $2 WHERE id = $1`, ruleID, groupID)
	require.NoError(t, err)
}

// TestProbeRuleGroupHardDeleteSetNull 是外键契约的锚点：硬删分组后 group_id 变 NULL。
//
// 变异判别力：
//   - 删掉 0007 里的 probe_rules_group_fk ⇒ 硬删分组时 PG 不报错、group_id 保持旧值
//     ⇒ readRuleGroupID 返回非 nil ⇒ 红。
//   - 把 ON DELETE SET NULL 改成默认 NO ACTION ⇒ 硬删分组本身被外键挡住（23503）
//     ⇒ hardDeleteGroup 里 require.NoError 直接红。
func TestProbeRuleGroupHardDeleteSetNull(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)

	inGroup := seedPGAccount(t, repos, tpl.ID, "fk-in")
	g := seedPGGroup(t, repos, "g-fk")
	require.NoError(t, repos.SetAccountGroups(ctx, inGroup.ID, []int64{g.ID}))

	// 规则的**选择器**是空的（该 owner 全部账号）：0008 之后业务代码不再写 group_id，
	// 所以这里只验死列的外键，不把选择器与它混在一起。
	rule := seedProbeRule(t, repos, "r-fk", domain.ProbeTargets{})
	require.Nil(t, readRuleGroupID(t, rule.ID), "前提：新规则不再写 group_id（代码停止读写该列）")

	// 夹具：把死列设回该分组，模拟 0007 时代的存量行（0008 的回填就是从这一列来的）。
	setRuleGroupID(t, rule.ID, g.ID)
	require.NotNil(t, readRuleGroupID(t, rule.ID), "前提：死列确实被设成该分组")

	// —— 关键动作：硬删分组 ——
	hardDeleteGroup(t, g.ID)

	require.Nil(t, readRuleGroupID(t, rule.ID),
		"B2 的外键契约：分组硬删后 probe_rules.group_id 必须被置 NULL（ON DELETE SET NULL）。"+
			"若仍是非 nil，说明 0007 的 probe_rules_group_fk 被删掉了——悬空引用会静默保留下来")

	// 而且它不影响行为面：选择器为空 ⇒ 该 owner 全部账号照旧入选（死列不进任何判据）。
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, rule.Targets, domain.PlatformAccountScope(), time.Now(), 256)
	require.NoError(t, err)
	require.Len(t, rows, 1, "死列不参与选择器：空选择器仍然命中该 owner 的全部账号")
	require.Equal(t, inGroup.ID, rows[0].AccountID)
}
