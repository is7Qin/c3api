// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// probe_rule_group_soft_delete_pg_test.go 是 **U2（fail-closed）的现场锚点**。
//
// 与 probe_rule_group_fk_pg_test.go（硬删只验外键）成对：
//   - 这里证明**软删分组**（deleted_at 置位、account_groups 行仍在）会让引用它的规则
//     命中 **0 个账号**——绝不退化成「该 owner 名下全部账号」。
//   - 那边证明 probe_rules.group_id 的外键语义（硬删 ⇒ SET NULL）仍然存在，但代码
//     已经不再读那一列（0008 把既有值回填进 targets.groups）。
//
// 为什么这条现场最贵：旧实现（0007 era）在「分组被软删」时退化为全部账号——一次
// 配置失误把探测范围与成本静默放大到全市。U2 裁决选择 fail-closed：坏引用只是
// 不匹配，读面用 `unmatched` 报告它（不区分不存在/他人/已软删，§6）。
//
// ⚠ 前提必须走**软删**路径（repos.Groups.DeleteGroup → deleted_at 置位）。
// 用硬删造前提会触发 FK，测到的是外键而不是本缺陷。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TestProbeRuleGroupSoftDelete 钉住软删的现场：分组软删后，规则引用它**命中 0**，
// 而 `unmatched.groups` 会把它报出来（unmatched 属于读面摘要，这里用
// CountProbeTargetMatches 直接证明那个摘要的数据面）。
func TestProbeRuleGroupSoftDelete(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	now := time.Now()
	tpl := seedPGTemplate(t, repos)

	inGroup := seedPGAccount(t, repos, tpl.ID, "soft-in")
	outside := seedPGAccount(t, repos, tpl.ID, "soft-out")
	g := seedPGGroup(t, repos, "g-soft")
	require.NoError(t, repos.SetAccountGroups(ctx, inGroup.ID, []int64{g.ID}))

	targets := domain.ProbeTargets{Groups: []int64{g.ID}}
	rule := seedProbeRule(t, repos, "r-soft", targets)

	// 前提：软删前，该选择器命中组内那个账号、且 unmatched 为空。
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, rule.Targets, domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Len(t, rows, 1, "前提：软删前组内 1 个账号入选")
	require.Equal(t, inGroup.ID, rows[0].AccountID)
	matches, err := repos.ProbeRules.CountProbeTargetMatches(ctx, targets, domain.PlatformAccountScope())
	require.NoError(t, err)
	require.Equal(t, int64(1), matches[repository.ProbeTargetRef{Dim: domain.ProbeTargetDimGroups, ID: g.ID}])
	_ = outside

	// —— 关键动作：走**软删**（与生产 DeleteGroup 同一条路径）——
	require.NoError(t, repos.Groups.DeleteGroup(ctx, g.ID))

	// 软删生效的旁证：读面看得到行，但 DeletedAt 已置位（ListGroups 会过滤掉它，
	// 因此下拉框里已经没有这个分组）。
	got, err := repos.Groups.GetGroup(ctx, g.ID)
	require.NoError(t, err, "软删不删行：单读仍能拿到")
	require.NotNil(t, got.DeletedAt, "前提：deleted_at 必须已置位（否则测的不是软删）")

	// 核心断言 1：命中 0（fail-closed）。若这里是 2，说明退化成了「全部账号」。
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, rule.Targets, domain.PlatformAccountScope(), now, 256)
	require.NoError(t, err)
	require.Empty(t, rows,
		"U2：软删分组 ⇒ 命中 0（绝不退化成「该 owner 名下全部账号」）。"+
			"若这里出现账号行，说明存活判据（gr.deleted_at IS NULL）漏了")

	// 核心断言 2：unmatched 的数据面（CountProbeTargetMatches）把它报成 0 命中。
	// 这条是「静默失败」的解药：写面允许坏引用落库（§5.1），读面必须能说出来。
	matches, err = repos.ProbeRules.CountProbeTargetMatches(ctx, targets, domain.PlatformAccountScope())
	require.NoError(t, err)
	require.Equal(t, int64(0), matches[repository.ProbeTargetRef{Dim: domain.ProbeTargetDimGroups, ID: g.ID}],
		"软删分组必须被上报为 0 命中（unmatched.groups 的数据源）")
}
