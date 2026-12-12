// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// P5 复验（rev3-perf）G3 addendum 的**服务层**用例：有界读面的窗口总额必须是
// LIMIT **之前**的精确值，截断必须是显式位。
//
//	by-group 默认模式：groups 被 `domain.OrgMaxGroups`（=100） 截断时
//	  - 顶层 requests/errors/tokens/cost = 仓储给的窗口总量（全部组之和），
//	  **不是** len(groups) 行相加；
//	  - TotalGroups = 仓储给的 LIMIT 前分组数，Truncated = TotalGroups > len(groups)。
//	owner usage：分组列表同样带 GroupsTotal / GroupsTruncated。
//	my-key：>MaxStatsListLimit 个 key 时 KeysTotal / KeysTruncated 显式。
//
// 变异（服务层改用截断行求和 / 不设置 truncated）⇒ 本文件红。真库 + 端到端版本在
// internal/repository 的 TestOrgUsageByGroupWindowTotalExactBeyondLimit 与
// internal/server 的 TestOrgUsageByGroupTruncationIsExplicit。

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// groupWindowStore 覆盖 OrgUsageByGroup：返回**被截断**的 groups（2 行），但窗口
// 总量是 LIMIT 前的 5 组之和 + TotalGroups=5（与真实仓储同语义：窗口函数在 LIMIT
// 前求值）。服务层据此必须回精确总额 + truncated=true。
type groupWindowStore struct {
	*fakeStore
	groups []domain.OrgUsageGroup
	window domain.OrgUsageGroupWindow
}

func (s groupWindowStore) OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	if groupID != 0 {
		return nil, nil, domain.OrgUsageGroupWindow{}, nil
	}
	return []domain.OrgUsageGroupDay{}, s.groups, s.window, nil
}

// newGroupWindowService 组织 1 存在的报表服务（保留期 30，与 P5 路由矩阵同值）。
func newGroupWindowService(t *testing.T, groups []domain.OrgUsageGroup, window domain.OrgUsageGroupWindow) *Service {
	t.Helper()
	f := newFakeStore()
	f.ensure()
	f.orgs[1] = &domain.Organization{ID: 1, Name: "window-org", Status: domain.OrgStatusActive}
	return &Service{store: groupWindowStore{fakeStore: f, groups: groups, window: window}, retention: domain.Retention{Stats: 30}}
}

// TestOrgUsageByGroupWindowTotalIsExact 变异：把服务层「用 window 总量」改成
// 「把 groups 各行相加」⇒ cost 断言 500 != 250 红。
func TestOrgUsageByGroupWindowTotalIsExact(t *testing.T) {
	ctx := context.Background()
	groups := []domain.OrgUsageGroup{
		{GroupID: 1, OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 1, Cost: 100}},
		{GroupID: 2, OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 1, Cost: 150}},
	}
	window := domain.OrgUsageGroupWindow{
		OrgUsageMeasures: domain.OrgUsageMeasures{Requests: 5, Cost: 500},
		TotalGroups:      5,
	}
	s := newGroupWindowService(t, groups, window)

	rep, err := s.GetMyOrgUsageByGroupReport(ctx, 1, intPtr(30), nil)
	require.NoError(t, err)
	require.Len(t, rep.Groups, 2, "列表被 LIMIT 截断（≤100 的防御性上界在此以替身模拟）")
	require.Equal(t, int64(5), rep.TotalGroups, "TotalGroups = LIMIT 前的分组数")
	require.True(t, rep.Truncated, "TotalGroups(5) > len(groups)(2) ⇒ truncated=true（禁止静默）")
	require.Equal(t, int64(5), rep.Requests, "窗口 requests = LIMIT 前全部组之和（不是截断行相加 = 2）")
	require.Equal(t, int64(500), rep.Cost, "窗口 cost = LIMIT 前全部组之和（截断行相加只有 250）")

	// owner usage 的分组列表：同样的显式位。
	usage, err := s.GetMyOrgUsageReport(ctx, 1, intPtr(30))
	require.NoError(t, err)
	require.Len(t, usage.Groups, 2)
	require.Equal(t, int64(5), usage.GroupsTotal)
	require.True(t, usage.GroupsTruncated)
}

// keysLimitStore 覆盖 ListKeysByUser：模拟「该用户名下有 201 个 key，列表按
// MaxStatsListLimit=200 截断」；total 恒为全量。
type keysLimitStore struct {
	*fakeStore
	keys  []*domain.Key
	total int64
}

func (s keysLimitStore) ListKeysByUser(ctx context.Context, userID int64, q repository.ListQuery) ([]*domain.Key, int64, error) {
	return s.keys, s.total, nil
}

// TestUserKeyUsageTruncationIsExplicit >200 key ⇒ KeysTotal/KeysTruncated 显式
// （D4：静默截断 = 报表与汇总少算而用户看不出来）。
func TestUserKeyUsageTruncationIsExplicit(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	f.ensure()
	keys := make([]*domain.Key, 0, MaxStatsListLimit)
	for i := 0; i < MaxStatsListLimit; i++ {
		keys = append(keys, &domain.Key{ID: int64(i + 1), UserID: 1, Name: fmt.Sprintf("k%d", i)})
	}
	s := &Service{
		store:     keysLimitStore{fakeStore: f, keys: keys, total: int64(MaxStatsListLimit) + 1},
		retention: domain.Retention{Stats: 30},
	}
	rep, err := s.UserKeyUsage(ctx, 1, intPtr(7), "")
	require.NoError(t, err)
	require.Equal(t, int64(MaxStatsListLimit+1), rep.KeysTotal, "KeysTotal = 该用户名下 key 总数（不是列表长度）")
	require.True(t, rep.KeysTruncated, "201 > 200 ⇒ keys_truncated=true（显式截断）")

	// 未截断时两个字段都如实（防止把 truncated 恒置 true 的假实现）。
	s2 := &Service{
		store:     keysLimitStore{fakeStore: f, keys: keys[:3], total: 3},
		retention: domain.Retention{Stats: 30},
	}
	rep2, err := s2.UserKeyUsage(ctx, 1, intPtr(7), "")
	require.NoError(t, err)
	require.Equal(t, int64(3), rep2.KeysTotal)
	require.False(t, rep2.KeysTruncated)
}
