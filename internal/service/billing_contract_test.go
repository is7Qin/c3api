// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// 本文件覆盖 service 层契约校验：组倍率范围（万分数）、
// service_tier policy 设置值域、用户余额负值。用户倍率按组经
// SetGroupAssignments 校验（见 assignment 测试）。

// intPtr *int 构造（service 包既有 ptr 为 string 专用）。
//
//go:fix inline
func intPtr(v int) *int { return new(v) }

func TestGroupMultiplierValidation(t *testing.T) {
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}, log: nil}
	ctx := context.Background()

	// 创建：nil = 未指定 → ×1（service 归一 10000 恒写入）；20000 显式；
	// 显式 0 = 免费组（API 边界 nullable 可表达，service 不再把 0
	// 当未指定）
	g, err := svc.CreateGroup(ctx, "g0", "", domain.GroupVisibilityPublic, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 10000, g.PriceMultiplier, "nil = 未指定 → ×1")
	g, err = svc.CreateGroup(ctx, "g1", "", domain.GroupVisibilityPublic, new(20000), nil, nil)
	require.NoError(t, err)
	require.Equal(t, 20000, g.PriceMultiplier)
	g, err = svc.CreateGroup(ctx, "g-free", "", domain.GroupVisibilityPublic, new(0), nil, nil)
	require.NoError(t, err)
	require.Equal(t, 0, g.PriceMultiplier, "显式 0 = 免费组（恒写入）")

	// 创建/更新超界 → 400
	_, err = svc.CreateGroup(ctx, "g2", "", domain.GroupVisibilityPublic, new(-1), nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.CreateGroup(ctx, "g3", "", domain.GroupVisibilityPublic, new(100001), nil, nil)
	require.ErrorIs(t, err, ErrInvalidInput)
	g.PriceMultiplier = 100001
	_, err = svc.UpdateGroup(ctx, g)
	require.ErrorIs(t, err, ErrInvalidInput)
}

func TestServiceTierPolicySettingValidation(t *testing.T) {
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}, log: nil}
	ctx := context.Background()

	// 三值均可
	for _, v := range []string{"passthrough", "strip", "reject"} {
		_, err := svc.UpdateSetting(ctx, "service_tier_policy_priority", v)
		require.NoError(t, err, "value=%s", v)
		_, err = svc.UpdateSetting(ctx, "service_tier_policy_flex", v)
		require.NoError(t, err, "value=%s", v)
		_, err = svc.UpdateSetting(ctx, "service_tier_policy_fast", v)
		require.NoError(t, err, "value=%s", v)
		_, err = svc.UpdateSetting(ctx, "service_tier_policy_ultrafast", v)
		require.NoError(t, err, "value=%s", v)
	}
	// 非法 → 400
	for _, key := range []string{"service_tier_policy_priority", "service_tier_policy_flex", "service_tier_policy_fast", "service_tier_policy_ultrafast"} {
		_, err := svc.UpdateSetting(ctx, key, "bogus")
		require.ErrorIs(t, err, ErrInvalidInput, "key=%s", key)
	}
	// 未知 key → 400（注册表）
	_, err := svc.UpdateSetting(ctx, "service_tier_policy_bogus", "passthrough")
	require.ErrorIs(t, err, ErrInvalidInput)
}

// TestServiceTierPolicy service_tier 转发策略读取：priority/flex/fast/ultrafast
// 四档分别按各自 key 取策略；缺失/未知值 → passthrough 默认；auto/未知档恒
// passthrough（TierUltrafast 新增显式分支，其余行为兼容）。
func TestServiceTierPolicy(t *testing.T) {
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}, log: nil}
	ctx := context.Background()

	// 重置四个 policy key（清空后快照回归默认 passthrough）。
	resetPolicy := func() {
		for _, k := range []string{"service_tier_policy_priority", "service_tier_policy_flex", "service_tier_policy_fast", "service_tier_policy_ultrafast"} {
			delete(fs.settings, k)
		}
		svc.reloadSettings(ctx)
	}
	// 设置：合法值走 UpdateSetting 全路径；bogus 绕过校验直种快照（读路径兜底）。
	setPolicy := func(key, value string) {
		t.Helper()
		if value == "bogus" {
			fs.settings[key] = &domain.Setting{Key: key, Type: domain.SettingTypeString, Value: value}
			svc.reloadSettings(ctx)
			return
		}
		_, err := svc.UpdateSetting(ctx, key, value)
		require.NoError(t, err)
	}

	cases := []struct {
		name  string
		tier  billing.Tier
		key   string // 空 = 缺失（测默认）
		value string
		want  billing.TierPolicyMode
	}{
		{"fast strip", billing.TierFast, "service_tier_policy_fast", "strip", billing.TierPolicyStrip},
		{"fast reject", billing.TierFast, "service_tier_policy_fast", "reject", billing.TierPolicyReject},
		{"fast 缺失 → passthrough", billing.TierFast, "", "", billing.TierPolicyPassthrough},
		{"fast 未知值 → passthrough", billing.TierFast, "service_tier_policy_fast", "bogus", billing.TierPolicyPassthrough},
		// ultrafast 独立档：按自己的 key 取策略（不落 priority/flex/fast 键）
		{"ultrafast strip", billing.TierUltrafast, "service_tier_policy_ultrafast", "strip", billing.TierPolicyStrip},
		{"ultrafast reject", billing.TierUltrafast, "service_tier_policy_ultrafast", "reject", billing.TierPolicyReject},
		{"ultrafast 缺失 → passthrough", billing.TierUltrafast, "", "", billing.TierPolicyPassthrough},
		{"ultrafast 未知值 → passthrough", billing.TierUltrafast, "service_tier_policy_ultrafast", "bogus", billing.TierPolicyPassthrough},
		// auto/未知档恒 passthrough（switch 默认语义，proxy 侧对 auto 短路）
		{"auto → passthrough", billing.TierAuto, "", "", billing.TierPolicyPassthrough},
		// 回归：priority/flex 仍按各自 key
		{"priority strip", billing.TierPriority, "service_tier_policy_priority", "strip", billing.TierPolicyStrip},
		{"flex reject", billing.TierFlex, "service_tier_policy_flex", "reject", billing.TierPolicyReject},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetPolicy()
			if tc.key != "" {
				setPolicy(tc.key, tc.value)
			}
			require.Equal(t, tc.want, svc.ServiceTierPolicy(tc.tier))
		})
	}
}
