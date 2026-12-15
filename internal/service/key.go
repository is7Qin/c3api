// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"fmt"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/pkg/cryptox"
	"github.com/is7qin/c3api/pkg/logx"
)

// ErrGroupNotEligible private 组未授予（key 创建组可选性校验；包装
// ErrInvalidInput → 400）。
var ErrGroupNotEligible = fmt.Errorf("%w: group is private and not granted to user", ErrInvalidInput)

// maxKeyQuotaMillis Key quota（累计计费单位）上限 = JavaScript
// Number.MAX_SAFE_INTEGER（2^53−1）：用户端 UI 以 Number 承载 quota，超过即
// 前端精度失真——API 边界直接拒绝（400），DB int64 类型不动。
const maxKeyQuotaMillis int64 = 9007199254740991

// CreateKey 用户自建 key（/api/user/keys POST）：
// 组可选性校验（public 或已授予 private）→ 用户门禁字段写库前预取：
// GetUser 前置——写后注册退化为纯内存 Upsert 不可失败 → cryptox 生成明文
// → 落库 → Auth 增量纯内存 Upsert。明文长期可查看/复制（列表/详情回显）。
// quota（累计计费单位）边界：0=不限；负数或超 maxKeyQuotaMillis → 400。
func (s *Service) CreateKey(ctx context.Context, userID int64, name string, groupID int64, maxConcurrency int, quota int64) (*domain.Key, error) {
	if name == "" || groupID <= 0 || maxConcurrency < 0 || quota < 0 || quota > maxKeyQuotaMillis {
		return nil, ErrInvalidInput
	}
	g, sub, err := s.checkGroupEligible(ctx, userID, groupID)
	if err != nil {
		return nil, err
	}
	// 用户门禁字段写库前预取（checkGroupEligible 本就在写前做 DB 读，
	// 前置 GetUser 零成本；返回组顺带预取 ProtocolConverts——增量注册字段
	// 同源）——写后 upsertKeyMetaInMemory 不可失败，失败窗口整体消失（新 raw
	// 永不蒸发）
	var user *domain.User
	if s.keys != nil {
		u, err := s.store.GetUser(ctx, userID)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		user = u
	}
	raw := cryptox.NewGroupKey()
	created, err := s.store.CreateKey(ctx, &domain.Key{
		UserID: userID, GroupID: groupID, Name: name,
		KeyRaw: raw,
		Status: domain.KeyStatusActive, MaxConcurrency: maxConcurrency,
		Quota: quota, QuotaUsed: 0,
	})
	if err != nil {
		return nil, mapRepoErr(err) // key_raw 唯一冲突 → ErrConflict（409）
	}
	created.GroupName = g.Name // 写路径行无组边（CreateKey 不做 eager-load）——显式回填组名
	// 组资格快照值：checkGroupEligible 已过 ⇒ true（不再读库）；订阅行随组资格
	// 结果一起返回（同一次读）⇒ 并发 floor 也进快照（与 LoadKeys 同源）。
	s.upsertKeyMetaInMemory(created, user, g, true, sub) // 写后注册纯内存（不可失败）
	// key 创建是多实例缺口（不进 invalidate）：其余实例鉴权快照需全量
	// Reload 覆盖（v1 不做增量定向）。
	s.publish(ctx, notify.Change{Keys: true})
	s.log.Info("key created", logx.Int64("id", created.ID), logx.Int64("user_id", userID), logx.String("name", name))
	return created, nil
}

// grantingSubscription 读一次用户当前订阅并归一到**授予期口径**（spec
// subscription-entitlement §4.2/E1-4）：只有 `domain.SubscriptionGrantsEntitlement`
// 为真的行才返回，否则 nil（`pending` 待支付/排期未到、`expired`、`canceled` 都不授予）。
//
// 这是订阅权益在 service 的**唯一读点**：组资格判据（`groupEntitled`）与用户可见组列表
// （`ListGroupsForUser`）共用它 ⇒ 一次读、一份派生。状态派生唯一在
// `domain.EffectiveSubscriptionStatus`，授予面唯一在
// `domain.SubscriptionGrantsEntitlement`——调用方**不要**再自己判 `sub.Status`
// （存储列会滞后于真值）。
//
// 返回行同时承载订阅授予的组命中判据（`sub.GroupID`）与并发 floor 的输入
// （`KeyMeta.UserMaxConc` 语义 max、0=∞）。
func (s *Service) grantingSubscription(ctx context.Context, userID int64) (*domain.Subscription, error) {
	sub, err := s.store.GetActiveSubscriptionByUser(ctx, userID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if sub == nil {
		return nil, nil
	}
	// 订阅授予 = 「此刻仍在授予期」：`GetActiveSubscriptionByUser` 的谓词含
	// `pending`（待支付/排期未到）不含终态，所以必须显式派生再门控。
	effective := domain.EffectiveSubscriptionStatus(sub.Status, sub.Source,
		sub.StartedAt, sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt,
		s.subscriptionNow())
	if !domain.SubscriptionGrantsEntitlement(effective) {
		return nil, nil // pending（待支付/排期未到）/ expired / canceled：不授予、不给 floor
	}
	return sub, nil
}

// groupEntitled 组资格判据的**唯一 Go 实现**（与 repository.KeyRepo.LoadKeys
// 的装载期折叠同一句话）：组存在且未软删 &&（visibility=public || 直接授予
// 命中 || active 组织授予命中 || 订阅授予命中；语义 A：组织授予的私有组对成员
// 可用；组织 disabled / 成员非 active ⇒ 授予不算）。组软删 ⇒ false（即使已
// 授予）；g == nil（缺失）⇒ false。**零值 = 拒绝（fail-closed）**的快照值由
// 调用方写出。服务侧两个消费面共用本实现：建 key/改组的可选性校验
// （checkGroupEligible）与本实例写路径的快照生产者（upsertKeyMetaInMemory 的三个
// 调用点）。用户可见组列表（ListGroupsForUser）**不**逐组调本函数（那是 N 次判定），
// 但复用同一个订阅读（grantingSubscription）与同一批来源谓词 ⇒ 结论同源。
//
// 第二个返回值是**授予期**订阅（`grantingSubscription` 的产物），否则 nil——它
// 同时承载订阅授予的组命中判据与并发 floor 的输入（`KeyMeta.UserMaxConc` 语义
// max）。
//
// 订阅读在 public/软删短路**之前**：floor 与组资格来源无关——public 组上的订阅
// 用户同样要拿到这一行，否则本实例写路径的快照与 LoadKeys 的装载期折叠分叉
// （LoadKeys 对 public 组也折叠 floor）。
func (s *Service) groupEntitled(ctx context.Context, userID int64, g *domain.Group) (bool, *domain.Subscription, error) {
	sub, err := s.grantingSubscription(ctx, userID)
	if err != nil {
		return false, nil, err
	}
	if g == nil || g.DeletedAt != nil {
		return false, sub, nil // 软删组/缺失组：即使有授予记录也不授权
	}
	if g.Visibility == domain.GroupVisibilityPublic {
		return true, sub, nil
	}
	assignments, err := s.store.ListAssignmentsByUser(ctx, userID)
	if err != nil {
		return false, sub, err
	}
	for _, a := range assignments {
		if a.GroupID == g.ID {
			return true, sub, nil
		}
	}
	orgGrants, err := s.store.ListOrgGrantsForUser(ctx, userID)
	if err != nil {
		return false, sub, mapRepoErr(err)
	}
	for _, grant := range orgGrants {
		if grant.GroupID == g.ID {
			return true, sub, nil
		}
	}
	// 订阅授予（第四来源）：只有授予期订阅且 group_id 命中本组才算。
	if sub != nil && sub.GroupID != nil && *sub.GroupID == g.ID {
		return true, sub, nil
	}
	return false, sub, nil
}

// checkGroupEligible 组可选性：组必须存在且未软删（缺失/软删 → 404——软删组
// 不可建孤儿 key）；private 组须有授予记录**或**由该用户的 active 组织授予
// **或**被其授予期订阅授予（语义 A：组织授予的私有组对成员可用；组织 disabled
// ⇒ 授予不算），都无 → 400（防越权使用专属容量池）。判据本身只此一处：
// groupEntitled（唯一 Go 实现）。返回组本身（getGroupLive 已加载——
// ProtocolConverts 预取零额外查询）与 groupEntitled 的订阅行（**同一次读**：
// 调用方据此写并发 floor——不二次读库，也不二次派生状态）。
func (s *Service) checkGroupEligible(ctx context.Context, userID, groupID int64) (*domain.Group, *domain.Subscription, error) {
	g, err := s.getGroupLive(ctx, groupID)
	if err != nil {
		return nil, nil, err
	}
	entitled, sub, err := s.groupEntitled(ctx, userID, g)
	if err != nil {
		return nil, nil, err
	}
	if !entitled {
		return nil, nil, ErrGroupNotEligible
	}
	return g, sub, nil
}

// ListAdminKeys 管理端全量 key 列表（/api/admin/keys，spec 2026-08-16）：全量
// 视角（不限归属用户）+ name/user_id/group_id 筛选 + sort 白名单
// id/name/created_at。脱敏在 handler 转换面（AdminKey 无 key 明文字段——
// 明文绝不下发管理端）。
func (s *Service) ListAdminKeys(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Key, int64, error) {
	if err := validateListQuery(q, listSortFields["admin_keys"]); err != nil {
		return nil, 0, err
	}
	return s.store.ListKeys(ctx, q)
}

// GetKey 用户取自己的 key 详情（/api/user/keys/{id} GET）。
func (s *Service) GetKey(ctx context.Context, userID, keyID int64) (*domain.Key, error) {
	return s.ownedKey(ctx, userID, keyID)
}

// ListKeys 用户自己的 key 列表（/api/user/keys GET）。
func (s *Service) ListKeys(ctx context.Context, userID int64, q inputmodel.ListQuery) ([]*domain.Key, int64, error) {
	if err := validateListQuery(q, listSortFields["keys"]); err != nil {
		return nil, 0, err
	}
	return s.store.ListKeysByUser(ctx, userID, q)
}

// UpdateKey 更新自己的 key（name/status/max_concurrency/quota/group_id；nil 字段
// 不变）。patch 化：只把显式字段传给 repo（nil = 不改），不再全行快照写回——
// 并发两个 PUT 改不同字段各自生效（不再静默覆盖先写者）。
// 无变更短路（先于任何组读取）：name/status/max/quota 全 nil 且 group_id 缺省或
// 等于当前组 → 直接返回当前行（零写库零发布零读组——即便当前组已软删也恒 200，
// 保持既有 no-op PUT 语义）。
// 改组：写库前预取目标组（变更组 → checkGroupEligible[public/已授予 private；
// 缺失/软删 404、未授予 400]；仅改其它字段 → getGroupLive(cur.GroupID)），失败
// → 更新零发生；写后以已取得组刷新鉴权快照（GroupID + ProtocolConverts）。
// 变更后 Auth 增量 Upsert（禁用/额度调整即时生效的 key 级路径）。
func (s *Service) UpdateKey(ctx context.Context, userID, keyID int64, name *string, status *domain.KeyStatus, maxConcurrency *int, quota *int64, groupID *int64) (*domain.Key, error) {
	cur, err := s.ownedKey(ctx, userID, keyID)
	if err != nil {
		return nil, err
	}
	if name != nil && *name == "" {
		return nil, ErrInvalidInput
	}
	if status != nil && !status.Valid() {
		return nil, ErrInvalidInput
	}
	if maxConcurrency != nil && *maxConcurrency < 0 {
		return nil, ErrInvalidInput
	}
	if quota != nil && (*quota < 0 || *quota > maxKeyQuotaMillis) {
		return nil, ErrInvalidInput
	}
	if groupID != nil && *groupID <= 0 {
		return nil, ErrInvalidInput
	}
	// 无变更短路（先于任何组读取）：显式 group_id 等于当前组且其余字段全 nil
	// → 零读组/零写/零发布（保持 no-op PUT 200，即便当前组已软删——A7 零回归）。
	changed := name != nil || status != nil || maxConcurrency != nil || quota != nil ||
		(groupID != nil && *groupID != cur.GroupID)
	if !changed {
		return cur, nil
	}
	// 写库前预取（同款纪律——失败 → 更新零发生，无"写库成功但内存未注册"
	// 窗口）：① 组——变更组走可选性校验（返回组本身），仅改其它字段走
	// getGroupLive（现状行为——仅此时当前组软删才 404）；② 用户门禁字段——
	// GetUser 前置，写后注册退化为纯内存 Upsert 不可失败（对齐 CreateKey/
	// RotateKey，见 key.go 同款注释）。
	var g *domain.Group
	var sub *domain.Subscription
	if groupID != nil && *groupID != cur.GroupID {
		g, sub, err = s.checkGroupEligible(ctx, userID, *groupID)
	} else {
		g, err = s.getGroupLive(ctx, cur.GroupID)
	}
	if err != nil {
		return nil, err
	}
	var user *domain.User
	if s.keys != nil {
		u, err := s.store.GetUser(ctx, userID)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		user = u
	}
	// 组资格快照值（写库前算好——失败 → 更新零发生）：变更组 ⇒
	// checkGroupEligible 已过（true，不再读库；订阅行同上）；未改组 ⇒
	// groupEntitled（**不得**改调 checkGroupEligible——老的非授权 key 仅改名/
	// 改额度/改上限时不能 400，只把当前资格 false/true 写进快照）。s.keys == nil
	// 时不写快照 → 跳过这次额外 DB 读（与上面 GetUser 守卫同款）。
	var entitled bool
	if s.keys != nil {
		if groupID != nil && *groupID != cur.GroupID {
			entitled = true
		} else if entitled, sub, err = s.groupEntitled(ctx, userID, g); err != nil {
			return nil, err
		}
	}
	updated, err := s.store.UpdateKey(ctx, &repository.KeyPatch{
		ID: keyID, Name: name, Status: status, MaxConcurrency: maxConcurrency, Quota: quota, GroupID: groupID,
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	updated.GroupName = g.Name                               // 写路径行无组边——显式回填组名（改组后回显新组名）
	s.upsertKeyMetaInMemory(updated, user, g, entitled, sub) // 写后注册纯内存（不可失败）
	s.publish(ctx, notify.Change{Keys: true})                // 改额度/状态/组 → 全实例 auth 快照全量 Reload
	return updated, nil
}

// RotateKey 轮换自己的 key（/api/user/keys/{id}/rotate）：新明文落库；旧明文
// 增量移除（立即失效）、新明文增量注册。用户门禁字段写库前预取：
// GetUser 前置——Delete 后只剩不可失败的内存 Upsert，失败窗口整体消失——
// DB 已轮换只留新明文时新 raw 永不蒸发。
func (s *Service) RotateKey(ctx context.Context, userID, keyID int64) (*domain.Key, error) {
	cur, err := s.ownedKey(ctx, userID, keyID)
	if err != nil {
		return nil, err
	}
	// GetUser 写库前预取（失败 → 轮换零发生，旧 key 原样可用）
	var user *domain.User
	if s.keys != nil {
		u, err := s.store.GetUser(ctx, userID)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		user = u
	}
	// 组转换方向写库前预取（同款纪律——失败 → 轮换零发生；新明文
	// 注册带组转换方向，不等 60s authSync 兜底）
	g, err := s.getGroupLive(ctx, cur.GroupID)
	if err != nil {
		return nil, err
	}
	// 组资格快照值（写库前算好——失败 → 轮换零发生）：复用 groupEntitled（与
	// LoadKeys 同判据；非授权 key 轮换不拒绝，只写 false 进快照）。s.keys == nil
	// 时不写快照 → 跳过这次额外 DB 读。
	var entitled bool
	var sub *domain.Subscription
	if s.keys != nil {
		if entitled, sub, err = s.groupEntitled(ctx, userID, g); err != nil {
			return nil, err
		}
	}
	raw := cryptox.NewGroupKey()
	updated, err := s.store.RotateKey(ctx, keyID, raw)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	updated.GroupName = g.Name // 写路径行无组边——显式回填组名（明文/组名均回显）
	if s.keys != nil {
		s.keys.Delete(cur.KeyRaw)
		s.upsertKeyMetaInMemory(updated, user, g, entitled, sub) // 写后注册纯内存（不可失败）
	}
	s.publish(ctx, notify.Change{Keys: true}) // 轮换 = 旧明文失效 + 新明文注册 → 全量覆盖
	s.log.Info("key rotated", logx.Int64("id", keyID), logx.Int64("user_id", userID))
	return updated, nil
}

// DeleteKey 删除自己的 key（/api/user/keys/{id} DELETE；Auth 增量移除——旧明文
// 立即失效）。
func (s *Service) DeleteKey(ctx context.Context, userID, keyID int64) error {
	cur, err := s.ownedKey(ctx, userID, keyID)
	if err != nil {
		return err
	}
	if err := s.store.DeleteKey(ctx, keyID); err != nil {
		return mapRepoErr(err)
	}
	if s.keys != nil {
		s.keys.Delete(cur.KeyRaw)
	}
	s.publish(ctx, notify.Change{Keys: true}) // 删除 → 全实例 auth 快照全量 Reload（旧明文立即失效）
	return nil
}

// ownedKey 取 key 并校验归属：非本人 key 一律按不存在处理（404，防越权探测
// 他人 key 存在性）。
// 软删 key 不可复活：repo GetKey 不过滤 deleted_at（GET 详情可查已删），
// 单点过滤覆盖 Get/Update/Rotate/Delete 全路——已删 key 一律 404（删除态不可
// 变，修复前 UpdateKey/RotateKey 可把已删 key 明文重入鉴权快照复活）。
func (s *Service) ownedKey(ctx context.Context, userID, keyID int64) (*domain.Key, error) {
	k, err := s.store.GetKey(ctx, keyID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if k.DeletedAt != nil {
		return nil, ErrNotFound
	}
	if k.UserID != userID {
		return nil, ErrNotFound
	}
	return k, nil
}

// upsertKeyMetaInMemory 纯内存增量注册（不可失败）：CreateKey/UpdateKey/
// RotateKey 的用户门禁字段已写库前预取——调用方保证 s.keys != nil 时 u 非 nil；
// g 同上（组配置预取与全量路径 LoadKeys 的 WithGroup 同源：ProtocolConverts 与
// ServiceTierForce.Compile() 都从该组对象派生，写后注册不可失败）。
//
// 两个判据快照都由调用方算好再传入（**不**在这里再发 DB 读——写后注册必须
// 不可失败）；s.keys == nil 时调用点跳过该读：
//   - `entitled` → `KeyMeta.GroupEntitled`（组资格；判据唯一在 groupEntitled /
//     checkGroupEligible）；
//   - `sub` → `KeyMeta.UserMaxConc`（并发下限）：**非 nil = 授予期订阅**
//     （`EffectiveSubscriptionStatus` ∈ {active,grace}，状态派生只在
//     groupEntitled 发生一次）。**语义 max、0 = ∞**：用户不限并发时 floor 不
//     生效（与 `LoadKeys` 装载期折叠同一句话，不是 max(0,floor)）。
func (s *Service) upsertKeyMetaInMemory(k *domain.Key, u *domain.User, g *domain.Group, entitled bool, sub *domain.Subscription) {
	if s.keys == nil {
		return
	}
	userMax := u.MaxConcurrency // 0 = ∞（floor 不生效）
	if userMax != 0 && sub != nil && sub.ConcurrencyFloor > userMax {
		userMax = sub.ConcurrencyFloor
	}
	meta := domain.KeyMeta{
		KeyID: k.ID, UserID: k.UserID, GroupID: k.GroupID,
		GroupEntitled: entitled,
		KeyStatus:     k.Status, KeyMaxConc: k.MaxConcurrency,
		HasQuota: k.HasQuota(), Quota: k.Quota, QuotaUsed: k.QuotaUsed,
		UserStatus: u.Status, UserMaxConc: userMax,
		ProtocolConverts: g.ProtocolConverts,
		ServiceTierForce: g.ServiceTierForce.Compile(),
	}
	s.keys.Upsert(k.KeyRaw, meta)
}
