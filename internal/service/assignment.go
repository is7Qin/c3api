// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"cmp"
	"context"
	"slices"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/logx"
)

// SetGroupAssignments 替换语义设置组的授予用户（PUT /api/admin/groups/{id}/
// assignments）：完整列表 = 授予结果（未列出即撤销，空数组 = 清空）。
// 幂等（Grant/Revoke 本身幂等）；用户/组必须存在且组未软删（缺失/软删 → 404，
// ）。整个替换循环包 WithTx：Grant/SetMultiplier/Revoke/组内读同一
// 事务，中途失败整体回滚——不再出现混合授予态。
// mults 可选：user_id → 该用户在该组的专属价格倍率（万分数，按组
// 组——用户在不同组可有不同倍率；nil 值 = 清除为未设置 → 回退组倍率；0 =
// 免费）。mults 的 key 必须 ⊆ userIDs（未列出的用户不改动既有倍率；未知用户
// → 400）。返回生效的 user_ids 列表 + 该组各授予用户的 post-state 倍率
// （user_ids 全量，nil = 未设置；response 回显用）。
// 授予/倍率变更影响计费倍率快照 → Multipliers() 定向刷新（assignment 倍率
// 变更不依赖全量 Reload）；授予集合本身是**组资格**判据输入（直接授予）→
// 本地 inv.Keys()（auth 快照全量 Reload）+ publish{Keys:true} 远端。
func (s *Service) SetGroupAssignments(ctx context.Context, groupID int64, userIDs []int64, mults map[int64]*int) ([]int64, map[int64]*int, error) {
	if _, err := s.getGroupLive(ctx, groupID); err != nil {
		return nil, nil, err
	}
	if len(userIDs) > 100 {
		return nil, nil, ErrInvalidInput
	}
	want := make(map[int64]bool, len(userIDs))
	for _, uid := range userIDs {
		if uid <= 0 || want[uid] {
			return nil, nil, ErrInvalidInput // 非法 id / 重复
		}
		want[uid] = true
		if _, err := s.store.GetUser(ctx, uid); err != nil {
			return nil, nil, mapRepoErr(err)
		}
	}
	for uid, m := range mults {
		if !want[uid] {
			return nil, nil, ErrInvalidInput // multipliers key 必须 ∈ user_ids
		}
		if m != nil && (*m < 0 || *m > 100000) {
			return nil, nil, ErrInvalidInput // 万分数 0~100000（API 边界正常值 0~10 换算）
		}
	}
	var post map[int64]*int
	err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
		cur, err := tx.ListAssignmentsByGroup(ctx, groupID)
		if err != nil {
			return err
		}
		post, err = s.applyGroupAssignments(ctx, tx, groupID, userIDs, mults, cur)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	// 组授予变化同时改变**组资格**判据（直接授予；未被授予的私有组 key 会
	// 变 403 / 被撤销的会变 403）⇒ 本地 auth 快照全量 Reload（Keys）+ 远端
	// broadcast；倍率快照照旧刷新，一条 NOTIFY 合并两个位。
	s.inv.Multipliers()
	s.inv.Keys()
	s.publish(ctx, notify.Change{Multipliers: true, Keys: true})
	s.log.Info("group assignments set", logx.Int64("group_id", groupID), logx.Int64("count", int64(len(userIDs))))
	return userIDs, post, nil
}

// applyGroupAssignments 组维度替换核心（SetGroupAssignments / SetUserGroups
// 共用；调用方负责存在性/合法性校验与 Multipliers() 刷新；变更经 tx 面——
// 整体回滚的前提）：cur = 组当前授予行，want = 目标授予集合（已校验
// 去重/存在/≤100），mults = 组内专属倍率更新（key ⊆ want，万分数已校验；
// nil = 清除为未设置）。幂等 Grant 新增 / SetAssignmentMultiplier 更新 /
// Revoke 撤销；返回 post-state 倍率（want 全量，未在 mults 的用户沿用旧值，
// nil = 未设置）。RevokeGroup 撤销授予不影响既有 key 使用权（语义待裁决：
// B 方案 = 撤销时停用该组该用户 key）——当前方案 A，零行为变化。
func (s *Service) applyGroupAssignments(ctx context.Context, tx repository.TxStore, groupID int64, want []int64, mults map[int64]*int, cur []*domain.GroupAssignment) (map[int64]*int, error) {
	have := make(map[int64]bool, len(cur))
	oldMult := make(map[int64]*int, len(cur))
	for _, a := range cur {
		have[a.UserID] = true
		oldMult[a.UserID] = a.PriceMultiplier
	}
	wantSet := make(map[int64]bool, len(want))
	for _, uid := range want {
		wantSet[uid] = true
		if !have[uid] {
			if err := tx.GrantGroup(ctx, groupID, uid); err != nil {
				return nil, err
			}
		}
	}
	for uid, m := range mults {
		if err := tx.SetAssignmentMultiplier(ctx, groupID, uid, m); err != nil {
			return nil, err
		}
	}
	for _, a := range cur {
		if !wantSet[a.UserID] {
			if err := tx.RevokeGroup(ctx, groupID, a.UserID); err != nil {
				return nil, err
			}
		}
	}
	post := make(map[int64]*int, len(want))
	for _, uid := range want {
		if m, ok := mults[uid]; ok {
			post[uid] = m
			continue
		}
		post[uid] = oldMult[uid]
	}
	return post, nil
}

// ListGroupsForUser 用户可选组列表（public 全部 + 已授予 private；/api/user/groups
// 只读，key 创建时选组）。
// ListGroupsForUser 用户可见组 + 每组的组织级倍率候选（**同一次 org 授予查询**）。
//
// 语义 A（组织授予的私有组对成员可见也可用，spec §12/P1 验收②）在这里与展示倍率
// 候选合并：两者是同一条判据的两个投影（可见性 = 行存在、价格 = 倍率非 nil），
// 消费方不必再查第二条 SQL（X6+X9）；org 授予为空时零额外分配、零额外查询。
// 返回的 map 只含非 NULL 倍率的授予（nil = 授予但不改价 → 调用方回退组默认）。
func (s *Service) ListGroupsForUser(ctx context.Context, userID int64) ([]*domain.Group, map[int64]int, error) {
	groups, err := s.store.ListGroupsForUser(ctx, userID)
	if err != nil {
		return nil, nil, mapRepoErr(err)
	}
	grants, err := s.store.ListOrgGrantsForUser(ctx, userID)
	if err != nil {
		return nil, nil, mapRepoErr(err)
	}
	if len(grants) == 0 {
		return groups, nil, nil
	}
	have := make(map[int64]struct{}, len(groups))
	for _, g := range groups {
		have[g.ID] = struct{}{}
	}
	orgMult := make(map[int64]int, len(grants))
	missing := make([]int64, 0, len(grants))
	for _, grant := range grants {
		if grant.PriceMultiplier != nil {
			orgMult[grant.GroupID] = *grant.PriceMultiplier
		}
		if _, ok := have[grant.GroupID]; !ok {
			missing = append(missing, grant.GroupID)
		}
	}
	if len(missing) > 0 {
		// 组行只经既有 ent 映射批量取（不复制 "groups" 列集；grants 已由 SQL
		// 过滤软删组）。一次 ID IN，替代逐 id GetGroup 的 N+1（X10）。
		extra, err := s.store.GetGroupsByIDs(ctx, missing)
		if err != nil {
			return nil, nil, mapRepoErr(err)
		}
		groups = append(groups, extra...)
		slices.SortFunc(groups, func(a, b *domain.Group) int { return cmp.Compare(a.ID, b.ID) })
	}
	return groups, orgMult, nil
}
