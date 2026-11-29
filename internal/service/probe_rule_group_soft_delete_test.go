// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_group_soft_delete_test.go 是 **I-1 写入面的锚点**（spec §9.1）。
//
// 缺陷的另一半：`ListGroups` 过滤 `deleted_at`，所以已软删的分组**不出现在下拉框
// 里**。若写入面只判「行还在」（`s.store.GetGroup` 不过滤软删），用户就能把规则
// 绑到一个界面上根本看不见的分组——「界面说的与行为不符」，与 I-1 同一类问题。
//
// 判据：`CreateProbeRule` 与 `UpdateProbeRule` 两条路径都必须返回 ErrInvalidInput。
// 两条路径共用一个 validateProbeRuleInput，但**必须都测**：UpdateProbeRule 在
// 校验之前还有一道 GetProbeRule 前置，任何一处顺序变化都会让某一条路径静默放开。
//
// 变异判别力：把 `s.getGroupLive` 换回 `s.store.GetGroup` ⇒ 两个「已软删分组 ⇒
// 400」子用例红（软删分组在 fakeStore 里仍然「存在」，于是校验通过、落到写库）。
//
// 注意：这里测的是「分组**变化**时仍然拒绝」，与「未变化则豁免」不对立——后者是
// probe_rule_group_change_test.go 的职责，两条纪律各自有一个锚点。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// seedSoftDeletedGroup 在 fakeStore 里放一个**已软删**的分组（行还在，deleted_at 有值）。
//
// 这正是软删与硬删的区别：硬删会让行消失（repo 返回 ErrNotFound），软删留下行，
// 因此只有主动检查 DeletedAt 才拦得住。
func seedSoftDeletedGroup(t *testing.T, fs *fakeStore, id int64) {
	t.Helper()
	gone := time.Now()
	fs.groups[id] = &domain.Group{ID: id, Name: "gone", PriceMultiplier: 10000, DeletedAt: &gone}
}

// TestProbeRuleRejectsSoftDeletedGroup 钉住写入面的存活校验。
func TestProbeRuleRejectsSoftDeletedGroup(t *testing.T) {
	ctx := context.Background()
	const goneID int64 = 9

	validInput := func(groupID *int64) ProbeRuleInput {
		return ProbeRuleInput{
			Name: "r", GroupID: groupID, Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		}
	}

	t.Run("create: 已软删分组 ⇒ ErrInvalidInput", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		seedSoftDeletedGroup(t, fs, goneID)
		id := goneID

		_, err := svc.CreateProbeRule(ctx, validInput(&id))
		require.ErrorIs(t, err, ErrInvalidInput,
			"已软删的分组在 ListGroups 里不可见 ⇒ 写入面必须拒绝，否则用户能把规则绑到"+
				"界面上不存在的分组（spec §9.1）")
		require.Zero(t, fs.probeRuleCreated.Name, "校验失败 ⇒ 不得落库")
	})

	t.Run("update: 已软删分组 ⇒ ErrInvalidInput", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		seedSoftDeletedGroup(t, fs, goneID)
		// 现有规则**不在**这个分组里 ⇒ 本次是一次真实的改绑（未变化的豁免不适用于此）。
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			7: {ID: 7, Revision: 1, Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true},
		}
		id := goneID

		_, err := svc.UpdateProbeRule(ctx, 7, validInput(&id))
		require.ErrorIs(t, err, ErrInvalidInput,
			"更新路径与新建路径共用 validateProbeRuleInput，必须同样拒绝软删分组")
		require.Zero(t, fs.probeRuleUpdateID, "校验失败 ⇒ 不得走到 UpdateProbeRule")
	})

	t.Run("对照组：存活分组仍可绑定", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		const liveID int64 = 10
		fs.groups[liveID] = &domain.Group{ID: liveID, Name: "alive", PriceMultiplier: 10000}

		_, err := svc.CreateProbeRule(ctx, validInput(idPtr(liveID)))
		require.NoError(t, err, "存活分组必须照常放行——否则上面的拒绝可能只是「凡是分组都拒」的假绿")
		require.NotNil(t, fs.probeRuleCreated.GroupID, "前提：确实落库且带着分组")
	})
}

// idPtr 取 int64 的地址（多行缩进下比内联 & 更可读）。
func idPtr(v int64) *int64 { return &v }
