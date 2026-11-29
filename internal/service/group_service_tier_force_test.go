// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestNormalizeServiceTierForce 表驱动钉住 service 层校验/归一口径：
// 合法三档、非字面量键（服务直调面）、空串/超长/空白/控制字节、同档/跨档
// 重复、总数上限、空列表与全空归一为 nil。
func TestNormalizeServiceTierForce(t *testing.T) {
	tooLong := strings.Repeat("m", serviceTierForceMaxModelLen+1)
	manyModels := make([]string, 0, serviceTierForceMaxModels+1)
	for i := 0; i <= serviceTierForceMaxModels; i++ {
		manyModels = append(manyModels, fmt.Sprintf("model-%d", i))
	}

	cases := []struct {
		name string
		in   map[string][]string
		want domain.ServiceTierForce
	}{
		{name: "nil", in: nil, want: nil},
		{name: "empty map", in: map[string][]string{}, want: nil},
		{name: "empty list tier is dropped", in: map[string][]string{"priority": {}}, want: nil},
		{name: "nil list tier is dropped", in: map[string][]string{"priority": nil}, want: nil},
		{
			name: "all three tiers",
			in: map[string][]string{
				"priority":  {"gpt-6-astra", "gpt-6.1-sol"},
				"ultrafast": {"gpt-6.2-sol"},
				"flex":      {"gpt-6-luna"},
			},
			want: domain.ServiceTierForce{
				"priority":  {"gpt-6-astra", "gpt-6.1-sol"},
				"ultrafast": {"gpt-6.2-sol"},
				"flex":      {"gpt-6-luna"},
			},
		},
		{
			name: "dotted and slashed model names preserved byte-exact",
			in:   map[string][]string{"priority": {"gpt-6.2-sol", "org/model.v1"}},
			want: domain.ServiceTierForce{"priority": {"gpt-6.2-sol", "org/model.v1"}},
		},
		{
			name: "max total models accepted",
			in:   map[string][]string{"priority": manyModels[:serviceTierForceMaxModels]},
			want: domain.ServiceTierForce{"priority": manyModels[:serviceTierForceMaxModels]},
		},
	}
	for _, tc := range cases {
		got, err := normalizeServiceTierForce(tc.in)
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, got, tc.name)
	}

	invalid := map[string]map[string][]string{
		"non-literal key":            {"Priority": {"gpt-6.2-sol"}},
		"unknown tier":               {"fast": {"gpt-6.2-sol"}},
		"empty tier key":             {"": {"gpt-6.2-sol"}},
		"empty model name":           {"priority": {""}},
		"over long model name":       {"priority": {tooLong}},
		"space in model name":        {"priority": {"gpt 6.2"}},
		"tab in model name":          {"priority": {"gpt\t6.2"}},
		"newline in model name":      {"priority": {"gpt\n6.2"}},
		"control byte in model name": {"priority": {"gpt\x016.2"}},
		"DEL byte in model name":     {"priority": {"gpt\x7f6.2"}},
		"same tier duplicate":        {"priority": {"gpt-6.2-sol", "gpt-6.2-sol"}},
		"cross tier duplicate":       {"priority": {"gpt-6.2-sol"}, "ultrafast": {"gpt-6.2-sol"}},
		"cross tier duplicate flex":  {"ultrafast": {"gpt-6.2-sol"}, "flex": {"gpt-6.2-sol"}},
		"total model count over cap": {"priority": manyModels},
	}
	for name, in := range invalid {
		_, err := normalizeServiceTierForce(in)
		require.ErrorIs(t, err, ErrInvalidInput, name)
	}
}

// TestCreateGroupServiceTierForce 钉住 CreateGroup 的归一与落值（fake store 保留
// 完整 *domain.Group）：缺省 nil → 无配置；非法配置 → 400 且不写库。
func TestCreateGroupServiceTierForce(t *testing.T) {
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}, log: nil}
	ctx := context.Background()

	g, err := svc.CreateGroup(ctx, "tier-g", "", domain.GroupVisibilityPublic, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, g.ServiceTierForce.IsZero(), "缺省 nil = 无配置")
	stored, err := svc.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.True(t, stored.ServiceTierForce.IsZero())

	force := map[string][]string{
		"ultrafast": {"gpt-6.2-sol", "gpt-6.2-astra"},
		"priority":  {"gpt-6-astra"},
	}
	g2, err := svc.CreateGroup(ctx, "tier-g2", "", domain.GroupVisibilityPublic, nil, nil, force)
	require.NoError(t, err)
	require.Equal(t, domain.ServiceTierForce(force), g2.ServiceTierForce)
	stored2, err := svc.GetGroup(ctx, g2.ID)
	require.NoError(t, err)
	require.Equal(t, domain.ServiceTierForce(force), stored2.ServiceTierForce)

	// empty list tier 归一删除；全空即 nil。
	g3, err := svc.CreateGroup(ctx, "tier-g3", "", domain.GroupVisibilityPublic, nil, nil,
		map[string][]string{"flex": nil})
	require.NoError(t, err)
	require.True(t, g3.ServiceTierForce.IsZero(), "空列表档位归一为无配置")

	// 非法配置：400 且不写库。
	_, err = svc.CreateGroup(ctx, "tier-bad", "", domain.GroupVisibilityPublic, nil, nil,
		map[string][]string{"bogus": {"m"}})
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = svc.GetGroup(ctx, 4)
	require.Error(t, err, "非法配置不得落库")
}

// TestUpdateGroupServiceTierForce 钉住 UpdateGroup 的全量替换语义：非空替换、
// 显式空 map 清空（落 nil）、nil 入参清空；非法配置 400 且原值保留。
func TestUpdateGroupServiceTierForce(t *testing.T) {
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}, log: nil}
	ctx := context.Background()

	g, err := svc.CreateGroup(ctx, "tier-upd", "", domain.GroupVisibilityPublic, nil, nil,
		map[string][]string{"priority": {"gpt-6-astra"}})
	require.NoError(t, err)

	// 非空 → 全量替换。
	g.ServiceTierForce = domain.ServiceTierForce{"flex": {"gpt-6-luna"}}
	upd, err := svc.UpdateGroup(ctx, g)
	require.NoError(t, err)
	require.Equal(t, domain.ServiceTierForce{"flex": {"gpt-6-luna"}}, upd.ServiceTierForce)
	stored, err := svc.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.Equal(t, domain.ServiceTierForce{"flex": {"gpt-6-luna"}}, stored.ServiceTierForce)

	// 显式空 map（PUT `{}`）→ 清空（落 nil）。
	stored.ServiceTierForce = domain.ServiceTierForce{}
	upd, err = svc.UpdateGroup(ctx, stored)
	require.NoError(t, err)
	require.True(t, upd.ServiceTierForce.IsZero(), "显式 {} 清空")
	cleared, err := svc.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.True(t, cleared.ServiceTierForce.IsZero())

	// 非法配置：400 且原值（无配置）保留。
	cleared.ServiceTierForce = domain.ServiceTierForce{"priority": {""}}
	_, err = svc.UpdateGroup(ctx, cleared)
	require.ErrorIs(t, err, ErrInvalidInput)
	after, err := svc.GetGroup(ctx, g.ID)
	require.NoError(t, err)
	require.True(t, after.ServiceTierForce.IsZero(), "非法配置不得落库")
}
