// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/pgretry"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// 组织政策轴的服务面（spec 2026-12-12-org-shared-balance P1，管理面
// /api/admin/organizations）。只承载**政策**：身份/成员/角色 + 组织级分组授予；
// payer、钱包、成员额度是 P2-P4，绝不在这里落地。
//
// 失效通路照既有 multipliers：政策写成功后 `inv.Multipliers()` +
// `publish(notify.Change{Multipliers:true})`——组织授予是倍率事实，复用既有的
// KindMultipliers，**不新增** `Change.Orgs`（多一个 Kind 就多一条装载路径与一份
// 广播矩阵，而载荷完全相同）。

// orgMaxMembers 单次成员替换的成员数上限（与 SetGroupAssignments 的 100 同量级）：
// 管理面 PUT 是**整体替换**，列表长度就是组织的成员规模上限。
// 分组授予的规模上限**不在这里**：唯一事实源是 `domain.OrgMaxGroups`（service 写面
// 校验与 repository by-group 读面的防御性 LIMIT 共用同一常量，禁止再定义第二份 100）。
const orgMaxMembers = 100

// orgMultiplierMax 倍率上限（万分数，= ×10，与 SetGroupAssignments 逐字一致；
// API 边界的正常值 0~10 换算成 0~100000）。
const orgMultiplierMax = 100000

// orgWriteRetryAttempts 替换事务的**兜底**重试次数：结构上同组织替换已由「组织行锁 +
// 统一入参排序」串行化（锁序 organizations → org_members → users），这里只兜 PG 仍
// 可能给出的 40P01/55P03（跨组织多语句、多实例同 org 行锁竞争超 lock_timeout 等）。
// 有界重试后仍冲突 ⇒ 映射 409（ErrConflict），绝不 500。
const orgWriteRetryAttempts = 3

// withOrgWriteRetry 执行组织替换事务：40P01/55P03 是有界可重试的事务级冲突
// （先例 `supplier` 的 applyWithRetry；替换式写入是集合语义，重放安全）。
// 退避 20ms×attempt；ctx 取消立即退出、不吞错。
func (s *Service) withOrgWriteRetry(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt < orgWriteRetryAttempts; attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if !pgretry.IsRetryableTxErr(err) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
		}
	}
	return err
}

// mapOrgWriteErr 组织替换事务的错误面：可重试事务冲突（重试耗尽）⇒ ErrConflict（409）；
// 其余走既有仓储错误映射。
func mapOrgWriteErr(err error) error {
	if pgretry.IsRetryableTxErr(err) {
		return fmt.Errorf("%w: concurrent organization write, retry", ErrConflict)
	}
	return mapRepoErr(err)
}

// orgListDefaultLimit / orgListMaxLimit 管理面组织列表的分页边界
// （org-admin-completeness S2）：缺省 50、上限 200。超上限**裁剪**（不是 400）——
// 与 roster/ledger 同口径；`status` 那种「以为筛了」的非法值才必须 400。
const (
	orgListDefaultLimit = 50
	orgListMaxLimit     = 200
)

// orgSearchMaxRunes 搜索词长度上限（组织名搜索 / roster email 搜索共用）：
// `ILIKE %q%` 无索引（spec §11.4 有意不建），词越长越接近全表扫；128 rune 足够
// 覆盖组织名（≤64）与邮箱（≤254 里可辨识的部分），越界按 400 拒而不是静默截断
// （截断会让「搜不到」变成静默行为）。
const orgSearchMaxRunes = 128

// ListOrganizations 组织列表（管理面 GET /api/admin/organizations，
// org-admin-completeness S2：搜索 + 状态筛选 + 分页）。
//
// `search` 同时匹配组织名与成员/owner 邮箱（谓词唯一在 repository.orgListWhere）；
// `total` 与 `items` 同行集（单一事实源）。`status` 非法值 ⇒ ErrInvalidInput（400）——
// 与 `GET /users` 的 `role` 宽松口径（未知非空值 → 200 空列表）**故意不同**：
// 管理台的状态筛选器若静默忽略非法值，管理员会以为「筛过了」而看不到组织消失的原因。
func (s *Service) ListOrganizations(ctx context.Context, search string, status *domain.OrgStatus, limit, offset int) ([]*domain.Organization, int64, error) {
	search = strings.TrimSpace(search)
	if len([]rune(search)) > orgSearchMaxRunes {
		return nil, 0, ErrInvalidInput
	}
	if status != nil && !status.Valid() {
		return nil, 0, ErrInvalidInput
	}
	switch {
	case limit <= 0:
		limit = orgListDefaultLimit
	case limit > orgListMaxLimit:
		limit = orgListMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	rows, total, err := s.store.ListOrganizationsPage(ctx, search, status, limit, offset)
	if err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return rows, total, nil
}

// GetOrganization 组织详情（GET /api/admin/organizations/{id}）：组织行 + 成员 +
// 组织级分组授予一次带回。管理面编辑器是**替换式**的（PUT 整份列表），所以读面
// 必须给出同一份形状，否则前端要拼两次请求才能回显当前状态。
//
// 授予列表只含**活组**的行：读面判据 = 写面 normalizeOrgAssignments 的「组必须
// 未软删」。否则 GET 会回显软删组的存量行，编辑器整份回写时该行必被写面拒 400
// （读写不对称死环，管理员连无关的授予变更都存不了）。软删组的存量行仍在库里
// （P3 对账/审计），但不再属于「可编辑的授予集」——见 repository.ListOrgGroupAssignments。
func (s *Service) GetOrganization(ctx context.Context, id int64) (*domain.Organization, []*domain.OrgMember, []*domain.OrgGroupAssignment, error) {
	org, err := s.organizationLive(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	members, err := s.store.ListOrgMembers(ctx, id)
	if err != nil {
		return nil, nil, nil, mapRepoErr(err)
	}
	assigns, err := s.store.ListOrgGroupAssignments(ctx, id)
	if err != nil {
		return nil, nil, nil, mapRepoErr(err)
	}
	return org, members, assigns, nil
}

// CreateOrganization 建组织（POST /api/admin/organizations）。createdBy 是当前
// 管理员的 user id（静态 token 场景为 0——组织行只记录「谁建的」，不做鉴权）。
func (s *Service) CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return nil, ErrInvalidInput
	}
	org, err := s.store.CreateOrganization(ctx, name, createdBy)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	s.invalidateOrgPolicy(ctx)
	s.log.Info("organization created", logx.Int64("id", org.ID), logx.String("name", org.Name))
	return org, nil
}

// CreateMyOrganization 用户自建组织（POST /api/user/me/org，tag=user；
// org-admin-completeness S1）。创建者成为该组织的 **owner**（唯一写者路径），
// 且该成员行的两个付款开关默认 `use_org_balance=true` / `fallback_personal=true`。
//
// # 与管理面 CreateOrganization 的分工（两条语义各占一个方法）
//
// 管理面那条「created_by 只做记录、不建成员行」——admin 不能被
// `org_members_active_user` 锁进单组织（见 repository.CreateOrganizationForOwner
// 的方法注释与 spec §6 S1）。本方法**不复用**那条 CTE，也不改它。
//
// # 事务形态：单条 CTE，不是多语句事务
//
// 组织 + 钱包 + owner 成员行 + `org_audit_log(org_create)` 一次往返原子完成
// （spec 钉死；因此不新增 TxStore 原语、不进 primitive/lock-order 门禁的封装箱）。
// 「已有 active 成员资格 ⇒ 409」的**唯一判据是部分唯一索引**
// `org_members_active_user`（23505 → repository.ErrConflict → 409）：应用层不做
// 「先查再插」——那会与索引分叉，并且并发双创建时恰好是错的判据。
//
// # 失效是三域，不是复用
//
//   - `invalidateOrgMembership`（Multipliers + **Users**）：新 owner 的授权快照
//     （auth.MembershipProvider）必须重装，否则 org 面 404 到一个 auth-sync 周期
//     （60s）——这正是 F5 修的那条通路；
//   - `RequestOrgFundReload`：资金域（org_wallets 行 + 成员两个开关）也变了。管理面
//     建组织只发 Multipliers（那时还没有成员行），本路径必须显式踢一次，否则新组织
//     的 owner 付款决议在 ≤10s 窗口里看不到自己的组织。
func (s *Service) CreateMyOrganization(ctx context.Context, userID int64, name string) (*domain.Organization, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return nil, ErrInvalidInput
	}
	org, err := s.store.CreateOrganizationForOwner(ctx, name, userID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	s.invalidateOrgMembership(ctx)
	if s.orgFundReload != nil {
		s.orgFundReload.RequestOrgFundReload()
	}
	s.log.Info("organization self-created", logx.Int64("id", org.ID),
		logx.String("name", org.Name), logx.Int64("owner_user_id", userID))
	return org, nil
}

// PatchOrganization 改名/禁停（PATCH /api/admin/organizations/{id}；nil = 不改）。
//
// `status='disabled'` 就是 kill switch：装载时 `org_active=false` 折进成员条目，
// 组织的分组授予立刻不再作用于成员（倍率回退组默认），P3 起还会在付款决议首判。
// 两个字段都缺省 → 直接回显当前行（零写库零发布，与既有 no-op PATCH 语义一致）。
func (s *Service) PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error) {
	org, err := s.organizationLive(ctx, id)
	if err != nil {
		return nil, err
	}
	if name == nil && status == nil {
		return org, nil
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" || len([]rune(trimmed)) > 64 {
			return nil, ErrInvalidInput
		}
		name = &trimmed
	}
	if status != nil && !status.Valid() {
		return nil, ErrInvalidInput
	}
	patched, err := s.store.PatchOrganization(ctx, id, name, status)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if status != nil {
		// kill switch 改变组织授予的活性 ⇒ 其成员的**组资格**判据随之变化：
		// 本地 auth 快照全量 Reload（Keys）+ 远端 broadcast；倍率权益同源 ⇒
		// Multipliers 保留。**一条** NOTIFY 合并两个位（不走
		// invalidateOrgPolicy——那条只有 Multipliers，且 name-only 仍走它）。
		s.inv.Multipliers()
		s.inv.Keys()
		s.publish(ctx, notify.Change{Multipliers: true, Keys: true})
	} else {
		// name-only（上面已确保 name != nil）：不改变任何判据输入（Multipliers
		// 照旧标记，Keys 不发）。
		s.invalidateOrgPolicy(ctx)
	}
	s.log.Info("organization patched", logx.Int64("id", id),
		logx.String("status", string(patched.Status)))
	return patched, nil
}

// ReplaceOrgMembers 成员替换式写入（PUT /api/admin/organizations/{id}/members）：
// 完整列表 = 目标成员集合（未列出即移除，空列表非法——owner 必填），
// ownerUserID 必须在 members 里。
//
// 校验顺序与 SetGroupAssignments 同构（先例）：组织存在（404）→ 上限/去重/存在性
// （400）→ 事务内替换。重复 id **去重**而不是报错——替换式的语义是集合，同一份
// 集合写两次必须等价（前端全选/手拼都可能带重复）。
func (s *Service) ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	want, err := s.normalizeOrgUserIDs(ctx, ownerUserID, userIDs)
	if err != nil {
		return nil, err
	}
	var post []*domain.OrgMember
	txErr := s.withOrgWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			var err error
			post, err = tx.ReplaceOrgMembers(ctx, orgID, ownerUserID, want)
			return err
		})
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	// 成员/角色集合变化 ⇒ 政策域 **与授权快照** 双失效（invalidateOrgMembership）。
	// 只发 Multipliers 会让「被 admin 撤掉 owner / 移出组织」的用户继续通过
	// RequireOrgOwner 的**读面**最多一个 auth-sync 周期（60s）——写命令有事务内
	// 二次校验（K9），读面没有。这正是裁决 P2-6 / 复验 F5 指的授权窗口：
	// 接上 Users ⇒ 走既有 Auth.Reload（去抖 ≤200ms），与 P4 owner 面的
	// accept/软删失效通路同一条。
	s.invalidateOrgMembership(ctx)
	s.log.Info("organization members set", logx.Int64("org_id", orgID),
		logx.Int64("count", int64(len(want))), logx.Int64("owner_user_id", ownerUserID))
	return post, nil
}

// ReplaceOrgGroupAssignments 组织级分组授予替换式写入
// （PUT /api/admin/organizations/{id}/group-assignments）：完整列表 = 目标授予
// 集合（未列出即撤销，空数组 = 清空），price_multiplier nil = 授予但不改价格、
// 0 = 该组对组织成员免费、0..100000 = 万分数倍率。
func (s *Service) ReplaceOrgGroupAssignments(ctx context.Context, orgID int64, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error) {
	if _, err := s.organizationLive(ctx, orgID); err != nil {
		return nil, err
	}
	want, err := s.normalizeOrgAssignments(ctx, assigns)
	if err != nil {
		return nil, err
	}
	var post []*domain.OrgGroupAssignment
	txErr := s.withOrgWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			var err error
			post, err = tx.ReplaceOrgGroupAssignments(ctx, orgID, want)
			return err
		})
	})
	if txErr != nil {
		return nil, mapOrgWriteErr(txErr)
	}
	// 组织授予变化改变其 active 成员的**组资格**判据（组织授予分支）：本地
	// auth 快照全量 Reload（Keys）+ 远端 broadcast；倍率快照照旧刷新（一条
	// NOTIFY 合并两个位）。**不能**发 Users——成员集合未变（既有门
	// org_membership_invalidation_test 钉住「授予替换不触发 Users」）。
	s.inv.Multipliers()
	s.inv.Keys()
	s.publish(ctx, notify.Change{Multipliers: true, Keys: true})
	s.log.Info("organization group assignments set", logx.Int64("org_id", orgID),
		logx.Int64("count", int64(len(want))))
	return post, nil
}

// organizationLive 组织存在性（缺失 → ErrNotFound ⇒ 404；组织只有软状态
// disabled，没有软删，所以「存在」就是唯一判据）。
func (s *Service) organizationLive(ctx context.Context, id int64) (*domain.Organization, error) {
	if id <= 0 {
		return nil, ErrInvalidInput
	}
	org, err := s.store.GetOrganization(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return org, nil
}

// normalizeOrgUserIDs 成员列表校验（纯内存 + 存在性）：owner 必填且在列表内、
// ≤100、重复去重（保序）、user id 必须存在。
//
// 「不存在 ⇒ 400」而不是 404：路径上定位的资源是组织（已校验），这里是**请求体**
// 里写了一个不存在的引用——那是输入错误，与「你要找的组织不存在」不是一回事。
func (s *Service) normalizeOrgUserIDs(ctx context.Context, ownerUserID int64, userIDs []int64) ([]int64, error) {
	if ownerUserID <= 0 {
		return nil, ErrInvalidInput
	}
	if len(userIDs) == 0 || len(userIDs) > orgMaxMembers {
		return nil, ErrInvalidInput
	}
	out := make([]int64, 0, len(userIDs))
	seen := make(map[int64]struct{}, len(userIDs))
	for _, uid := range userIDs {
		if uid <= 0 {
			return nil, ErrInvalidInput
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	if _, ok := seen[ownerUserID]; !ok {
		return nil, ErrInvalidInput
	}
	for _, uid := range out {
		if _, err := s.store.GetUser(ctx, uid); err != nil {
			if isMissingReference(err) {
				return nil, ErrInvalidInput
			}
			return nil, mapRepoErr(err)
		}
	}
	// **排序是并发正确性要求，不是展示偏好**：替换写按列表顺序逐行 upsert，
	// 两个会话若按相反顺序更新同一对成员行就会 ABBA 死锁（40P01 ⇒ 500）。
	// 入口排序 ⇒ 所有事务按同一全序加锁（X4，零 DDL）。
	slices.Sort(out)
	return out, nil
}

// normalizeOrgAssignments 授予列表校验：≤100、group_id > 0 且去重（保序）、
// 倍率 0..100000、组必须存在且未软删（软删组 → 400，与「不存在 id ⇒ 400」同口径）。
//
// 读写同判据：GET 详情不会回显软删组的存量行（repository.ListOrgGroupAssignments
// 只取活组），所以编辑器整份回写不会携带它；替换写的撤销差集也读同一窄化集合，
// 存量行原地保留、不被静默删除。
func (s *Service) normalizeOrgAssignments(ctx context.Context, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error) {
	if len(assigns) > domain.OrgMaxGroups {
		return nil, ErrInvalidInput
	}
	out := make([]*domain.OrgGroupAssignment, 0, len(assigns))
	seen := make(map[int64]struct{}, len(assigns))
	for _, a := range assigns {
		if a == nil || a.GroupID <= 0 {
			return nil, ErrInvalidInput
		}
		if _, dup := seen[a.GroupID]; dup {
			continue
		}
		seen[a.GroupID] = struct{}{}
		if a.PriceMultiplier != nil && (*a.PriceMultiplier < 0 || *a.PriceMultiplier > orgMultiplierMax) {
			return nil, ErrInvalidInput
		}
		if _, err := s.getGroupLive(ctx, a.GroupID); err != nil {
			if isMissingReference(err) {
				return nil, ErrInvalidInput
			}
			return nil, mapRepoErr(err)
		}
		out = append(out, &domain.OrgGroupAssignment{GroupID: a.GroupID, PriceMultiplier: a.PriceMultiplier})
	}
	// 同成员面：授予替换写同样按列表顺序逐行 upsert，入口按 group_id 排序保证
	// 并发会话共用同一加锁全序（X4，防 40P01）。
	slices.SortFunc(out, func(a, b *domain.OrgGroupAssignment) int {
		return cmp.Compare(a.GroupID, b.GroupID)
	})
	return out, nil
}

// invalidateOrgPolicy 政策写后的失效（**仅**不改变组资格的写路径：建组织与
// PatchOrganization 的 name-only；逐字照 SetGroupAssignments 的 Multipliers
// 半份）：本地去抖 + NOTIFY 广播同一份 KindMultipliers。改变组资格判据输入的
// 写路径（PatchOrganization(status) / ReplaceOrgGroupAssignments）显式发
// Multipliers + Keys 两个位（本地 inv.Keys() + publish{Multipliers, Keys}）。
func (s *Service) invalidateOrgPolicy(ctx context.Context) {
	s.inv.Multipliers()
	s.publish(ctx, notify.Change{Multipliers: true})
}

// isMissingReference 判「请求体引用的实体不存在」（仓储层的 ErrNotFound 与已被
// getGroupLive 映射过的 service.ErrNotFound 两种形态都算）。调用点是**用户**与**组**
// 引用校验（与 org 无关，R2 P2-1 改名）：组织写面把它们统一降级成 400——请求体里
// 写了不存在的引用是输入错误，而不是「你要找的资源不存在」。
func isMissingReference(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, storeerr.ErrNotFound)
}
