// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// probe_rule_group_fk_pg_test.go 是 **0011 的 contract 在 PG 上的本地证据**：
// `probe_rules.group_id` 与它的外键 `probe_rules_group_fk` 都已随 contract 消失。
//
// 历史（0007 → 0010）：这一列曾是「单组选择器」，声明
// `REFERENCES public."groups" ("id") ON DELETE SET NULL`，硬删分组时被置 NULL。0008 把
// 既有值回填进 `targets.groups` 之后代码停止读写它，0011 的 contract 把物理列删掉，
// 外键随之消失（PG 的依赖语义，不靠任何显式断言）。
//
// 所以本文件从「断言 SET NULL 仍然生效」翻转成「断言列与约束都不存在」——
// 判据翻转是有意的（spec probe-facts-only §8.3 第 10 行）：contract 之后还留着一列
// `group_id`，就等于给「哪一份选择器是真的」留下第二个候选答案。
//
// 反向证据同样重要：硬删一个被 `targets.groups` 引用的分组**不得**影响规则行
// （选择器是 jsonb，没有外键）——匹配语义靠 `probeTargetPredicate` 的存活判据兑现，
// 与 `probe_rule_group_soft_delete_pg_test.go` 的软删用例同源。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// hardDeleteGroup 硬删分组（业务动词 DeleteGroup 是软删，不触发级联）。
//
// 先把组内账号从 account_groups 里摘掉：那一条外键是 ON DELETE CASCADE，直接删分组
// 会连带删掉成员行（本身是正确行为），但会让本用例的观察面多出一个变量。
func hardDeleteGroup(t *testing.T, groupID int64) {
	t.Helper()
	pool := probeRuleFixturePool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `DELETE FROM public.account_groups WHERE group_id = $1`, groupID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM public."groups" WHERE id = $1`, groupID)
	require.NoError(t, err)
}

// TestProbeRuleLegacyGroupColumnGone 断言 0011 之后 probe_rules 上不再有 group_id，
// 且 `probe_rules_group_fk` 约束一并消失。
func TestProbeRuleLegacyGroupColumnGone(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)

	inGroup := seedPGAccount(t, repos, tpl.ID, "fk-in")
	g := seedPGGroup(t, repos, "g-fk")
	require.NoError(t, repos.SetAccountGroups(ctx, inGroup.ID, []int64{g.ID}))

	// 选择器用 targets.groups 表达（唯一一份选择器真相）。
	rule := seedProbeRule(t, repos, "r-fk", domain.ProbeTargets{Groups: []int64{g.ID}})

	pool := probeRuleFixturePool(t)
	var columnGone, constraintGone bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM information_schema.columns
		                     WHERE table_schema = 'public' AND table_name = 'probe_rules'
		                       AND column_name = 'group_id')`).Scan(&columnGone))
	require.True(t, columnGone, "0011 之后 probe_rules.group_id 必须不存在")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'probe_rules_group_fk')`).
		Scan(&constraintGone))
	require.True(t, constraintGone, "0011 之后 probe_rules_group_fk 必须不存在（列没了，外键随之消失）")

	// 反向证据：硬删被选择器引用的分组 → 规则行不受影响（jsonb 无外键），
	// 但匹配语义由存活判据 fail-closed：该分组不再命中任何账号。
	before := rule.Targets
	hardDeleteGroup(t, g.ID)

	after, err := repos.ProbeRules.GetProbeRule(ctx, rule.ID)
	require.NoError(t, err, "分组被硬删不得影响规则行（选择器是 jsonb，没有外键）")
	require.Equal(t, before, after.Rule.Targets, "规则的选择器必须原样保留（不因外部删除被改写）")

	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, rule.Targets, domain.PlatformAccountScope(), time.Now(), 256)
	require.NoError(t, err)
	require.Empty(t, rows,
		"被硬删的分组必须让选择器命中 0（fail-closed：绝不退化成「全部账号」）")
}
