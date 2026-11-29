// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_group_sentinel_test.go 钉住 group_id 的**两个面**不能混为一谈：
//
//	查询参数面（spec §3.7）：0 = 未分组，NULL = 不过滤，>0 = 该分组
//	存储列面（spec §1.1）  ：只有 NULL（= 全部账号）/ >0（= 该分组）
//
// 为什么必须归一：probe_rules.group_id 是 groups(id) 的外键（ON DELETE SET NULL）。
// groups 里不可能有 id=0，所以把查询面的哨兵 0 原样落库会被 PG 拒绝（23503），
// 对外表现为 500 而不是 400 —— 用户只是选了「未分组」，却拿到一个服务器错误。
//
// 推论（读面同样依赖它）：**规则路径永远看不到 group_id = 0**。resolveProbeRuleGroupID
// 里 `*GroupID == 0 ⇒ nil` 是防御性分支，不是「未分组」的正确表达方式；把它改成
// `return rule.GroupID` 会让 0 落到 DueAndMissing 的 `NOT EXISTS` 分支（= 不在任何
// 组里 = 探 0 个账号），规则静默停摆。见 probe_rule_worker.go 同款警告。
//
// 变异判别力：
//   - 删掉 validateProbeRuleInput 里 `== 0 ⇒ nil` 的归一 ⇒ 本用例红
//     （fakeStore 会看到 GroupID 指向 0）。
//   - 改成「拒绝 0」⇒ 本用例红（拿到 ErrInvalidInput 而不是成功）。
//   - 把归一挪到「分组未变化」比对**之前**也无害（0 与 NULL 在存储面同义），
//     但搬走归一本身一定红。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// newProbeRuleSvc 造一个只带探测规则持久面的 service（fakeStore 会捕获写入）。
func newProbeRuleSvc(t *testing.T) (*Service, *fakeStore) {
	t.Helper()
	fs := newFakeStore()
	svc := New(Deps{Store: fs, Invalidate: NopInvalidator{}, EmailCodeStore: testEmailCodes})
	return svc, fs
}

// TestProbeRuleGroupSentinelZeroNormalizedToNull 是 0→NULL 归一的锚点。
func TestProbeRuleGroupSentinelZeroNormalizedToNull(t *testing.T) {
	ctx := context.Background()
	zero := int64(0)

	t.Run("create: 0 ⇒ NULL", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		_, err := svc.CreateProbeRule(ctx, ProbeRuleInput{
			Name: "r", GroupID: &zero, Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		})
		require.NoError(t, err, "选「未分组」是合法请求，不得 400")
		require.Nil(t, fs.probeRuleCreated.GroupID,
			"存储面必须收到 NULL：group_id 是 groups(id) 外键，0 会被 23503 拒绝")
	})

	t.Run("create: nil 保持 nil", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		_, err := svc.CreateProbeRule(ctx, ProbeRuleInput{
			Name: "r", GroupID: nil, Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		})
		require.NoError(t, err)
		require.Nil(t, fs.probeRuleCreated.GroupID)
	})

	t.Run("create: 负数仍拒绝", func(t *testing.T) {
		svc, _ := newProbeRuleSvc(t)
		neg := int64(-1)
		_, err := svc.CreateProbeRule(ctx, ProbeRuleInput{
			Name: "r", GroupID: &neg, Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		})
		require.ErrorIs(t, err, ErrInvalidInput, "负数不是任何一种合法形态，必须是 400")
	})

	t.Run("update: 0 ⇒ NULL", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		existing := domain.ProbeRule{ID: 7, Revision: 1, Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true}
		fs.probeRuleByID = map[int64]domain.ProbeRule{7: existing}

		_, err := svc.UpdateProbeRule(ctx, 7, ProbeRuleInput{
			Name: "r", GroupID: &zero, Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		})
		require.NoError(t, err)
		// 断言必须读 **update** 收到的 payload：probeRuleCreated 还是上一次 create
		// 的值（本子用例没 create），拿它断言恒真 —— 那正是 momus I4 抓到的空断言。
		require.Equal(t, int64(7), fs.probeRuleUpdateID, "前提：确实走了 update 路径")
		require.Nil(t, fs.probeRuleUpdated.GroupID,
			"更新路径同样要归一（两条写路径共用一个 validateProbeRuleInput，这里钉住不会分叉）")
	})
}
