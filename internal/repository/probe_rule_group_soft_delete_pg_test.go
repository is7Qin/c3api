// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository_test

// probe_rule_group_soft_delete_pg_test.go 是 **I-1 前提的现场锚点**（spec §9.1）。
//
// 与 probe_rule_group_fk_pg_test.go（硬删）成对：那边证明硬删会被
// `ON DELETE SET NULL` 自动置 NULL，这边证明**软删不会**——`probe_rules.group_id`
// 仍指着那个「列表里已经不显示」的分组。
//
// 为什么这条现场必须钉住：整张 spec §9.1 的裁定都建立在这个缺口上。如果哪天
// 软删也把 group_id 置空，worker 侧的有效分组解析就成了无效代码（更糟：它会
// 掩盖「解析逻辑写错了」这件事）。所以这里**正面断言 group_id 仍是该分组**。
//
// ⚠ 前提必须走**软删**路径（repos.Groups.DeleteGroup → deleted_at 置位）。
// 用硬删造前提会触发 FK `ON DELETE SET NULL`，测到的是外键而不是本缺陷。
//
// 变异判别力：把 DeleteGroup 换成硬删（或给 probe_rules 加触发器置 NULL）
// ⇒ readRuleGroupID 返回 nil ⇒ 红。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestProbeRuleGroupSoftDeleteKeepsGroupID 钉住软删的现场：分组软删后，
// probe_rules.group_id **仍然**是那个分组（外键不会被触发），而且拿它去查
// DueAndMissing 会命中「组内账号」——这正是界面说「全部账号」而实际只探该组的
// 那个不一致。
func TestProbeRuleGroupSoftDeleteKeepsGroupID(t *testing.T) {
	repos := newPGRepos(t)
	ctx := context.Background()
	tpl := seedPGTemplate(t, repos)

	inGroup := seedPGAccount(t, repos, tpl.ID, "soft-in")
	outside := seedPGAccount(t, repos, tpl.ID, "soft-out")
	g := seedPGGroup(t, repos, "g-soft")
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, inGroup.ID, []int64{g.ID}))

	rule := seedProbeRule(t, repos, "r-soft", &g.ID)
	require.NotNil(t, readRuleGroupID(t, rule.ID), "前提：规则确实绑在分组上")

	// —— 关键动作：走**软删**（与生产 DeleteGroup 同一条路径）——
	require.NoError(t, repos.Groups.DeleteGroup(ctx, g.ID))

	// 软删生效的旁证：读面看得到行，但 DeletedAt 已置位（ListGroups 会过滤掉它，
	// 因此下拉框里已经没有这个分组）。
	got, err := repos.Groups.GetGroup(ctx, g.ID)
	require.NoError(t, err, "软删不删行：单读仍能拿到")
	require.NotNil(t, got.DeletedAt, "前提：deleted_at 必须已置位（否则测的不是软删）")

	// 本条用例的核心断言：外键**没有**被触发。
	require.NotNil(t, readRuleGroupID(t, rule.ID),
		"I-1 现场：软删不触发 ON DELETE SET NULL ⇒ probe_rules.group_id 仍指向已软删的分组。"+
			"若这里是 nil，说明软删也被置空了 —— 那 worker 侧的有效分组解析就成了死代码")

	// 现场的另一半：拿这个（已指向软删分组的）id 去查，DueAndMissing 仍然只命中
	// 组内那个账号 —— 界面说「全部账号」（组不在下拉框里），实际只探该组。
	rows, err := repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, &g.ID, domain.PlatformAccountScope(), time.Now(), 256)
	require.NoError(t, err)
	require.Len(t, rows, 1, "组内 1 个账号入选")
	require.Equal(t, inGroup.ID, rows[0].AccountID)
	require.NotEqual(t, outside.ID, rows[0].AccountID,
		"这就是不一致本身：组外账号被排除，而界面以为规则在探「全部账号」")

	// 修复的落点：worker 解析出「分组不存活」后传 nil ⇒ 该 owner 名下全部账号入选。
	// （这里直接验证退化语义本身；解析函数的判别力在 service 侧的
	// TestWorkerResolvesRuleGroupLiveness。）
	rows, err = repos.ProbeRuleStates.DueAndMissing(ctx,
		rule.ID, rule.Revision, nil, domain.PlatformAccountScope(), time.Now(), 256)
	require.NoError(t, err)
	require.Len(t, rows, 2, "传 nil ⇒ 退化为全部账号（2 个），与硬删路径同一语义")
}
