// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqlgraph"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/key"
)

// keyAdminSortFields /api/admin/keys sort 白名单（spec 2026-08-16 用户规格：仅
// id/name/created_at 三键）；用户端 keySortFields（8 键）不动。
var keyAdminSortFields = map[string]string{
	"id": key.FieldID, "name": key.FieldName, "created_at": key.FieldCreatedAt,
}

// KeyRepo 客户端 API key（独立表）持久化。
type KeyRepo struct {
	client *ent.Client
	// driver 为 raw SQL（AddQuotaUsed 单语句 CASE 批量更新）用：与 txDriver
	// 组合保证 raw SQL 与 ent 构建器同事务连接（WithTx 同构）。
	driver dialect.Driver
}

func (r *KeyRepo) CreateKey(ctx context.Context, k *domain.Key) (*domain.Key, error) {
	row, err := r.client.Key.Create().
		SetUserID(k.UserID).
		SetGroupID(k.GroupID).
		SetName(k.Name).
		SetKeyRaw(k.KeyRaw).
		SetStatus(key.Status(k.Status)).
		SetMaxConcurrency(k.MaxConcurrency).
		SetQuota(k.Quota).
		SetQuotaUsed(k.QuotaUsed).
		Save(ctx)
	if err != nil {
		if sqlgraph.IsUniqueConstraintError(err) {
			return nil, fmt.Errorf("%w: key_raw=%q", ErrConflict, k.KeyRaw)
		}
		return nil, err
	}
	return toDomainKey(row), nil
}

// GetKey 取单个 key（不过滤软删——GET 单个可查已删项）。走 Query/Only 而非
// client.Key.Get：需 eager-load 组边（`Get` 不接受 `With*`），组边按软删过滤
// （组存活时回填 GroupName，非存活 → nil → 空串）。ownedKey 写路径（Update/
// Rotate/Delete）经此多一次组查询——低频，可接受。
func (r *KeyRepo) GetKey(ctx context.Context, id int64) (*domain.Key, error) {
	row, err := r.client.Key.Query().
		Where(key.IDEQ(id)).
		WithGroup(func(q *ent.GroupQuery) { q.Where(group.DeletedAtIsNil()) }).
		Only(ctx)
	if err != nil {
		return nil, errMissingID(err, id)
	}
	return toDomainKey(row), nil
}

// QuotaUsed 读单 key 当前已用额度（预算复核点读：本地预算耗尽时
// SELECT quota_used——DB 权威值，usage.Recorder 批量增量回写后滞后 ≤ flush
// 间隔；复核成功才重新分配本地预算）。热路径不调（仅复核慢路径）。
func (r *KeyRepo) QuotaUsed(ctx context.Context, id int64) (int64, error) {
	v, err := r.client.Key.Query().Where(key.IDEQ(id)).Select(key.FieldQuotaUsed).Int(ctx)
	if err != nil {
		return 0, errMissingID(err, id)
	}
	return int64(v), nil
}

// GetKeyByRaw 按明文取 key（已软删 key 按未找到处理——deleted_at IS NULL
// 过滤 → 返回 (nil, nil)）；未找到返回 (nil, nil)。生产无调用方（快照
// LoadKeys 全量供鉴权；测试消费面）。
func (r *KeyRepo) GetKeyByRaw(ctx context.Context, raw string) (*domain.Key, error) {
	row, err := r.client.Key.Query().Where(key.KeyRawEQ(raw), key.DeletedAtIsNil()).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainKey(row), nil
}

// ListKeys 管理端全量 key 列表（/api/admin/keys，spec 2026-08-16；与 ListKeysByUser
// 并存——管理面全量视角 + UserID/GroupID 收窄，用户面行为不变）。三筛选参数
// （name/user_id/group_id）AND 组合，零值不过滤；软删过滤（count 同谓词——
// pred 复用，对齐 ListGroups）；sort 白名单 keyAdminSortFields 三键。
func (r *KeyRepo) ListKeys(ctx context.Context, q ListQuery) ([]*domain.Key, int64, error) {
	pred := r.client.Key.Query().Where(key.DeletedAtIsNil())
	if q.Name != "" {
		pred = pred.Where(key.NameContainsFold(q.Name))
	}
	if q.UserID > 0 {
		pred = pred.Where(key.UserIDEQ(q.UserID))
	}
	if q.GroupID > 0 {
		pred = pred.Where(key.GroupIDEQ(q.GroupID))
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	order, err := sortOrder(q, keyAdminSortFields)
	if err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	// 组名回填：仅行查询挂存活过滤 eager-load（Count 复用 pred 不加边）；
	// 软删组被过滤 → Edges.Group == nil → GroupName 留空。
	rows, err := pred.
		WithGroup(func(gq *ent.GroupQuery) { gq.Where(group.DeletedAtIsNil()) }).
		Order(order).Offset(q.Offset).Limit(q.Limit).All(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*domain.Key, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainKey(row))
	}
	return out, int64(total), nil
}

func (r *KeyRepo) ListKeysByUser(ctx context.Context, userID int64, q ListQuery) ([]*domain.Key, int64, error) {
	// 软删除：列表默认过滤已删（count 同谓词——pred 复用）；GET 单个不过滤。
	pred := r.client.Key.Query().Where(key.UserIDEQ(userID), key.DeletedAtIsNil())
	if q.Name != "" {
		pred = pred.Where(key.NameContainsFold(q.Name))
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	order, err := sortOrder(q, keySortFields)
	if err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	// 组名回填：仅行查询挂存活过滤 eager-load（Count 复用 pred 不加边）。
	rows, err := pred.
		WithGroup(func(gq *ent.GroupQuery) { gq.Where(group.DeletedAtIsNil()) }).
		Order(order).Offset(q.Offset).Limit(q.Limit).All(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*domain.Key, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainKey(row))
	}
	return out, int64(total), nil
}

// KeyPatch key 更新补丁（对齐 UserPatch 范式）：显式字段 = 请求显式提供的字段；
// nil = 不改（仅 Set 非 nil 列——并发两个 PUT 改不同字段各自生效，不再全列
// 无条件写回覆盖先写者）。
// quota_used 不写——Recorder 派生计数器（核实：service 层无任何路径
// 意图写该列，全字段写回会覆盖 AddQuotaUsed 增量 → 永久少记、gate 超用
// 不 429）；ent Save re-SELECT 返回行 → 调用方拿到的 QuotaUsed 反为 DB 新鲜
// 值，upsertKeyMetaInMemory 顺带同步最新。
// **唯一例外**：Quota 显式设为 0（= 不限）时同步清零 quota_used——见 UpdateKey
// （不限额度下"已用"无意义，且累计语义会让旧消耗带进下一次设额）。
type KeyPatch struct {
	ID             int64
	Name           *string
	Status         *domain.KeyStatus
	MaxConcurrency *int
	Quota          *int64
	GroupID        *int64
}

// UpdateKey 按 patch 更新 name/status/max_concurrency/quota/group_id（不写 key_raw——
// 明文变更仅 CreateKey/RotateKey 路径）；仅 Set 非 nil 列，nil = 该列不动。
// 组切换仅改 key.group_id（FK 指向存活组由 service 层 checkGroupEligible 保证）。
func (r *KeyRepo) UpdateKey(ctx context.Context, p *KeyPatch) (*domain.Key, error) {
	upd := r.client.Key.UpdateOneID(p.ID)
	if p.Name != nil {
		upd.SetName(*p.Name)
	}
	if p.Status != nil {
		upd.SetStatus(key.Status(*p.Status))
	}
	if p.MaxConcurrency != nil {
		upd.SetMaxConcurrency(*p.MaxConcurrency)
	}
	if p.Quota != nil {
		upd.SetQuota(*p.Quota)
		// 额度显式设为 0（= 不限）→ 同步清零累计消耗。两条理由：
		//  ① 不限额度下"已用"无意义——留着只会让 UI 显示"已用 $X / 不限"；
		//  ② 它是**累计**上限，不清零则旧消耗会带进下一次设额（用户刚设好额度
		//     就被历史消耗挡住）。
		// 这是 quota_used 的唯一服务端写点。与 Recorder 增量回写的交错安全：
		// AddQuotaUsed 带 "quota" > 0 守卫，行锁串行化下两种提交顺序都收敛到 0
		// （回写先 → 被本次清零覆盖；清零先 → 回写被 WHERE 排除）。
		if *p.Quota == 0 {
			upd.SetQuotaUsed(0)
		}
	}
	if p.GroupID != nil {
		upd.SetGroupID(*p.GroupID)
	}
	row, err := upd.Save(ctx)
	if err != nil {
		return nil, errMissingID(err, p.ID)
	}
	return toDomainKey(row), nil
}

// RotateKey 轮换 key：换明文单值（旧明文立即失效，新明文入库）。
func (r *KeyRepo) RotateKey(ctx context.Context, id int64, newRaw string) (*domain.Key, error) {
	row, err := r.client.Key.UpdateOneID(id).SetKeyRaw(newRaw).Save(ctx)
	if err != nil {
		if sqlgraph.IsUniqueConstraintError(err) {
			return nil, fmt.Errorf("%w: key_raw=%q", ErrConflict, newRaw)
		}
		return nil, errMissingID(err, id)
	}
	return toDomainKey(row), nil
}

// DeleteKey 软删除：deleted_at 置值（行保留留审计；鉴权快照按 deleted_at
// IS NULL 过滤 → 已删 key 鉴权拒绝，GET 单个仍可查已删项）。bulk Update
// （无 re-SELECT）单语句；0 行命中 = 缺 id → ErrNotFound（与 errMissingID 同格式）。
func (r *KeyRepo) DeleteKey(ctx context.Context, id int64) error {
	n, err := r.client.Key.Update().Where(key.IDEQ(id)).SetDeletedAt(time.Now()).Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	return nil
}

// DeleteKeysByGroup 软删除组的全部 key（组删除级联——deleted_at 置值，行保留
// 不破坏 key.group_id 外键），返回本次被软删的明文列表（Auth 增量清理用；
// 已软删 key 过滤——其明文此前已从 Auth 移除，重复返回无意义）。
// 原子化：单条原生 SQL UPDATE + RETURNING 合一——SELECT 与 UPDATE 之间
// 无窗口（并发新建 key 不会落在读-写间隙里被静默软删且明文不在返回列表）；
// 先例 AddQuotaUsed（r.driver 为 raw SQL 入口，与 ent 构建器同事务连接）。
func (r *KeyRepo) DeleteKeysByGroup(ctx context.Context, groupID int64) ([]string, error) {
	const q = `UPDATE "keys" SET "deleted_at" = now() WHERE "group_id" = $1 AND "deleted_at" IS NULL RETURNING "key_raw"`
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, q, []any{groupID}, rows); err != nil {
		return nil, fmt.Errorf("delete keys by group %d: %w", groupID, err)
	}
	defer rows.Close()
	var raws []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		raws = append(raws, raw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return raws, nil
}

// LoadKeys 构建 Auth 鉴权快照：key_raw（明文）→ KeyMeta（含归属用户状态/
// 并发/额度/组资格）。热路径数据源（reload 时一次查询；请求路径零 DB）。
//
// 崩溃修复：旧实现 `WithUser()` eager-load 的 m2o 邻接跳生成
// `SELECT * FROM users WHERE id IN (全部 key 的归属用户 id)`——key 数
// >65,535（用户数也随之超限）即超 PG 参数上限 65535。改为分片：先全表扫
// key id（零参数），按 ≤inChunkSize 切块逐块 `Where(key.IDIn(块))` 加载
// （单块 key ≤8192，其 m2o 邻接 IN ≤8192 个用户 id——每 key 恰一个归属
// 用户，邻接恒被块大小约束）。
//
// 组资格（`KeyMeta.GroupEntitled`，请求期硬生效）：输入由本方法自装——**三条
// 批量查询各恰一次**（不在 key 分块循环内；不随 key 数增长，不是 N+1；key 集为
// 空时空 map 早返回，三条查询都不跑）：
//   - 直接授予全量 `(user_id, group_id)`；
//   - 组织授予全量折叠（active 成员 × 组织授予）；
//   - 订阅授予候选行（四来源之一；SQL 唯一文本都在 group_entitlement_sql.go）。
//
// 任一失败 → 返回 error（fail-safe：`Auth.Reload` 保留旧快照，见 proxy/auth.go）。
// 判据（与 service.groupEntitled 同一句话）：组存在且未软删 &&（visibility=public
// || 直接授予命中 || active 组织授予命中 || 订阅授予命中）。**组软删 ⇒ false
// （即使已授予）**。
//
// 订阅授予是**装载期派生**（spec subscription-entitlement E1）：存储的 `status`
// 会滞后于真值（唯一落库写点是 sweep 的 `recomputeStatusTx`），所以候选行由
// `domain.EffectiveSubscriptionStatus` 逐行派生一次（`now` 每次 LoadKeys 取一次），
// 再由 `domain.SubscriptionGrantsEntitlement` 判授予面（= `active`/`grace` 才折叠，
// 与 service 同一份判据）——`pending`（待支付/排期未到）、`expired`、`canceled` 一律
// 不授予，`floor` 同样受该状态门控（不授予就不抬并发）。
// 并发下限（`KeyMeta.UserMaxConc`）语义 **max、0=∞**：用户不限并发时 floor 不生效。
func (r *KeyRepo) LoadKeys(ctx context.Context) (map[string]domain.KeyMeta, error) {
	// 软删除：已删 key 不进鉴权快照（id 扫描即过滤；分块查询按 id 白名单继承）。
	keyIDs, err := r.client.Key.Query().Where(key.DeletedAtIsNil()).Order(ent.Asc(key.FieldID)).IDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("load keys (scan ids): %w", err)
	}
	// 空库 / 全部 key 已软删 ⇒ 早返回空 map（无 error），三条授予全表查询与
	// 分块循环都不跑——没有任何 key 要标资格，全表折叠的结果无处可落。
	if len(keyIDs) == 0 {
		return map[string]domain.KeyMeta{}, nil
	}
	// 组资格判据输入（三条批量查询，各恰一次；失败 → error，由旧快照保留兜底）。
	directGrants, err := r.loadGroupPairs(ctx, loadDirectGrantPairsSQL, "direct grants")
	if err != nil {
		return nil, err
	}
	orgGrants, err := r.loadGroupPairs(ctx, loadOrgGrantPairsSQL, "org grants")
	if err != nil {
		return nil, err
	}
	// 订阅授予：候选行 + 装载期状态派生（`now` 取一次——同一次装载里所有订阅
	// 用同一个时刻，避免「一部分按过期算、一部分按未过期算」的摇摆）。
	subGrants, floors, err := r.loadSubscriptionEntitlementRows(ctx, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.KeyMeta, len(keyIDs))
	// 组级强制 service_tier 的 matcher 按组缓存：chunks 循环外建、同一组只编译
	// 一次（组配置在鉴权快照里共享同一枚只读 matcher，热路径按模型一次查找）。
	matchers := make(map[int64]*domain.ServiceTierForceMatcher)
	chunks := chunkIDs(keyIDs, inChunkSize)
	for i, chunk := range chunks {
		rows, err := r.client.Key.Query().
			Where(key.IDIn(chunk...)).
			WithUser().
			WithGroup().
			All(ctx)
		if err != nil {
			return nil, fmt.Errorf("load keys (chunk %d/%d, %d ids): %w", i+1, len(chunks), len(chunk), err)
		}
		for _, row := range rows {
			meta := domain.KeyMeta{
				KeyID:      row.ID,
				UserID:     row.UserID,
				GroupID:    row.GroupID,
				KeyStatus:  domain.KeyStatus(row.Status),
				KeyMaxConc: row.MaxConcurrency,
				HasQuota:   row.Quota > 0,
				Quota:      row.Quota,
				QuotaUsed:  row.QuotaUsed,
			}
			if row.Edges.User != nil {
				meta.UserStatus = domain.UserStatus(row.Edges.User.Status)
				// 并发下限（设计 §8.2「只抬不压」）：语义 max、**0 = ∞ 保持 0**
				// （用户不限并发时 floor 不生效——不是 max(0,floor)）。floor 已由
				// 订阅状态门控（pending/expired/canceled 不进 floors）。
				userMax := row.Edges.User.MaxConcurrency // 0 = ∞
				if userMax != 0 {
					if f := floors[row.UserID]; f > userMax {
						userMax = f
					}
				}
				meta.UserMaxConc = userMax
			}
			// 组级 protocol_convert / service_tier_force 快照（热路径分支数据源；
			// 组软删窗口内行仍在 → 值照旧，快照一致性由 Reload 收敛）。
			if g := row.Edges.Group; g != nil {
				meta.ProtocolConverts = toDomainProtocolConverts(g.ProtocolConvert)
				if _, ok := matchers[g.ID]; !ok {
					matchers[g.ID] = toDomainServiceTierForce(g.ServiceTierForce).Compile()
				}
				meta.ServiceTierForce = matchers[g.ID]
				// 组资格（零值 = 拒绝 fail-closed）：组未软删 &&（public ||
				// 直接授予 || active 组织授予 || 订阅授予）。组软删 ⇒ false
				// （即使已授予）。组边缺失（g == nil，理论上 FK 保证不出现）⇒
				// 保持零值拒绝。
				pair := [2]int64{row.UserID, g.ID}
				_, directlyGranted := directGrants[pair]
				_, orgGranted := orgGrants[pair]
				_, subGranted := subGrants[pair]
				meta.GroupEntitled = g.DeletedAt == nil &&
					(domain.GroupVisibility(g.Visibility) == domain.GroupVisibilityPublic ||
						directlyGranted || orgGranted || subGranted)
			}
			out[row.KeyRaw] = meta
		}
	}
	return out, nil
}

// loadGroupPairs 执行一条 `(user_id, group_id)` 行集批量查询并折叠成集合
// （组资格装载用；每次 LoadKeys 各恰一次，SQL 文本在 group_entitlement_sql.go）。
// 失败包调用方语义前缀（what）并保留原错误链（ctx 取消可由 errors.Is 判定）。
func (r *KeyRepo) loadGroupPairs(ctx context.Context, query, what string) (map[[2]int64]struct{}, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, []any{}, rows); err != nil {
		return nil, fmt.Errorf("load keys (%s): %w", what, err)
	}
	defer rows.Close()
	pairs := make(map[[2]int64]struct{})
	for rows.Next() {
		var userID, groupID int64
		if err := rows.Scan(&userID, &groupID); err != nil {
			return nil, fmt.Errorf("load keys (%s): %w", what, err)
		}
		pairs[[2]int64{userID, groupID}] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load keys (%s): %w", what, err)
	}
	return pairs, nil
}

// loadSubscriptionEntitlementRows 执行订阅授予候选行查询并**在装载期派生**
// （每次 LoadKeys 恰一次；SQL 唯一文本在 group_entitlement_sql.go）。返回两个
// 折叠结果，都受同一状态门控（状态派生唯一在 `domain.EffectiveSubscriptionStatus`、
// 授予面唯一在 `domain.SubscriptionGrantsEntitlement`）：
//
//   - grants：`(user_id, group_id)` 集合——仅派生状态过
//     `domain.SubscriptionGrantsEntitlement`（= active|grace）且 `group_id IS NOT NULL`
//     的行；
//   - floors：`user_id → concurrency_floor`——同一状态门控（不授予就不抬并发），
//     同用户多行取 max（`subscriptions_one_active_user` 已保证 ≤1 行，这里按语义
//     取 max 而不是依赖索引形状）。
//
// 失败包 `load keys (subscription entitlement)` 前缀并保留原错误链（ctx 取消可由
// `errors.Is` 判定）；LoadKeys 原样上抛 ⇒ `Auth.Reload` 保留旧快照（fail-safe）。
func (r *KeyRepo) loadSubscriptionEntitlementRows(ctx context.Context, now time.Time) (map[[2]int64]struct{}, map[int64]int, error) {
	const what = "subscription entitlement"
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, loadSubscriptionEntitlementRowsSQL, []any{}, rows); err != nil {
		return nil, nil, fmt.Errorf("load keys (%s): %w", what, err)
	}
	defer rows.Close()
	grants := make(map[[2]int64]struct{})
	floors := make(map[int64]int)
	for rows.Next() {
		var (
			userID     int64
			groupID    *int64 // 纯额度套餐（NULL）⇒ 只出 floor
			floor      int
			status     string
			source     string
			startedAt  time.Time
			periodEnd  time.Time
			autoRenew  bool
			graceDays  int
			canceledAt *time.Time
		)
		if err := rows.Scan(&userID, &groupID, &floor, &status, &source,
			&startedAt, &periodEnd, &autoRenew, &graceDays, &canceledAt); err != nil {
			return nil, nil, fmt.Errorf("load keys (%s): %w", what, err)
		}
		// 状态判据唯一在 domain（不在 SQL、不在这里重写四分支）：存储 status 可能
		// 滞后于真值（sweep 未跑），装载期必须自己派生。
		effective := domain.EffectiveSubscriptionStatus(
			domain.SubscriptionStatus(status), domain.SubscriptionSource(source),
			startedAt.UTC(), periodEnd.UTC(), autoRenew, graceDays, canceledAt, now)
		// 授予面判据也唯一在 domain（`SubscriptionGrantsEntitlement`）：这里再写一遍
		// `active || grace` 就是第二份真值（改门只在 domain 生效）。
		if !domain.SubscriptionGrantsEntitlement(effective) {
			continue // pending（待支付/排期未到）/ expired / canceled：不授予、不抬并发
		}
		if groupID != nil {
			grants[[2]int64{userID, *groupID}] = struct{}{}
		}
		if floor > floors[userID] {
			floors[userID] = floor
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("load keys (%s): %w", what, err)
	}
	return grants, floors, nil
}

// AddQuotaUsed 批量回写 key 额度消耗（增量；Recorder 节奏，内存权威，
// DB 滞后 ≤ flush 间隔）。单条 SQL CASE 批量更新替代逐 key UpdateOneID 轮询
// （验收：10k 逐 key 额度写回是统计面慢 flush 3-5min 周期根因之一）。
// key 已删（不在 IN 列表）静默跳过——回写无意义（与旧逐 key
// ent.IsNotFound 跳过语义一致）。调用方（usage.Recorder.flushStats）按
// quotaBatchSize 分块并以块为失败回灌原子单位——本方法单语句全成或全败。
func (r *KeyRepo) AddQuotaUsed(ctx context.Context, deltas map[int64]int64) error {
	if len(deltas) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`UPDATE "keys" SET "quota_used" = "quota_used" + CASE "id" `)
	args := make([]any, 0, len(deltas)*2)
	ids := make([]string, 0, len(deltas))
	for id, d := range deltas {
		if d == 0 {
			continue // 零增量无回写价值
		}
		idx := len(args) + 1
		b.WriteString("WHEN $")
		b.WriteString(strconv.Itoa(idx))
		b.WriteString(" THEN $")
		b.WriteString(strconv.Itoa(idx + 1))
		b.WriteByte(' ')
		args = append(args, id, d)
		ids = append(ids, strconv.FormatInt(id, 10))
	}
	if len(ids) == 0 {
		return nil
	}
	// "quota" > 0 守卫：无额度 key（quota = 0 = 不限）恒不累计——把"无额度 key
	// 恒 0"这条不变量从 gate 的条目簿记下沉到写入方，同时封死"额度刚被清零、
	// 本实例或他实例仍在途的增量随后回写"这条复活路径（UpdateKey 清零后，
	// 迟到的回写不得把已用量带回来）。
	b.WriteString(`ELSE "quota_used" END, "updated_at" = now() WHERE "quota" > 0 AND "id" IN (`)
	b.WriteString(strings.Join(ids, ", "))
	b.WriteByte(')')
	var res sql.Result
	return r.driver.Exec(ctx, b.String(), args, &res)
}
