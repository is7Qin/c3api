// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqlgraph"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/group"
	"github.com/is7qin/c3api/internal/ent/groupassignment"
	"github.com/is7qin/c3api/internal/ent/proxy"
	"github.com/is7qin/c3api/internal/loadport"
)

// GroupRepo 承担调度器 Loader 的快照数据源（LoadGroupsAccounts/LoadGroupAccounts）。
type GroupRepo struct {
	client *ent.Client
	// driver 为成员关系全表扫描用（LoadGroupsAccounts；与 user_repo 同构——
	// 普通 client 与 tx client 均可用）。
	driver dialect.Driver
	// mismatchMu 保护 lastMismatches：装载在 publisher.mu 下串行，但读取方
	// （调度器装配 / 用例）与装载方不保证同一 goroutine。
	mismatchMu     sync.Mutex
	lastMismatches []loadport.ExtCredentialMismatch
}

// accountGroupsMembershipSQL 全量成员关系（account_id, group_id）扫描。
// 零 IN 参数——见 LoadGroupsAccounts 注释（ent m2m 跳查询的 IN 上限问题）。
const accountGroupsMembershipSQL = `SELECT account_id, group_id FROM account_groups`

func (r *GroupRepo) CreateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	// price_multiplier 恒写入（service 层把缺省归一为 10000 = ×1：
	// API 边界 nullable float64 可表达显式 0 = 免费组，repo 不再把 0 当"未指定"
	// 跳过落列）。DB 默认 10000 为兜底。
	q := r.client.Group.Create().
		SetName(g.Name).
		SetDescription(g.Description).
		SetVisibility(group.Visibility(g.Visibility)).
		SetPriceMultiplier(g.PriceMultiplier).
		// protocol_convert 恒写入（service 层把缺省归一为空数组；JSON 列自动
		// 序列化 []string，空数组 = off = 不转换）。
		SetProtocolConvert(protocolConvertStrings(g.ProtocolConverts))
	// service_tier_force：可空列，零值不调用 Set（列缺省 ⇒ SQL NULL；ent 的
	// JSON 写入对 nil map 会写 JSON null 而不是 SQL NULL，所以必须分设置/清除）。
	if !g.ServiceTierForce.IsZero() {
		q = q.SetServiceTierForce(map[string][]string(g.ServiceTierForce))
	}
	row, err := q.Save(ctx)
	if err != nil {
		if sqlgraph.IsUniqueConstraintError(err) {
			return nil, fmt.Errorf("%w: name=%q", ErrConflict, g.Name)
		}
		return nil, err
	}
	return toDomainGroup(row), nil
}

func (r *GroupRepo) GetGroup(ctx context.Context, id int64) (*domain.Group, error) {
	row, err := r.client.Group.Get(ctx, id)
	if err != nil {
		return nil, errMissingID(err, id)
	}
	return toDomainGroup(row), nil
}

// GetGroupsByIDs 批量取组（id IN 一次查询，替代逐 id GetGroup 的 N+1；先例
// TemplateRepo.GetTemplatesByIDs）。供用户面「组可见性 union」用：org 授予的组
// 不在 base 列表里时一次取回。调用方已由 SQL 过滤软删组，这里不过滤（与 GetGroup
// 同口径：id 存在即返回；缺失 id 静默省略，调用方按结果集对齐）。
func (r *GroupRepo) GetGroupsByIDs(ctx context.Context, ids []int64) ([]*domain.Group, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := r.client.Group.Query().Where(group.IDIn(ids...)).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.Group, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainGroup(row))
	}
	return out, nil
}

func (r *GroupRepo) ListGroups(ctx context.Context, q ListQuery) ([]*domain.Group, int64, error) {
	// 软删除：列表默认过滤已删（count 同谓词——pred 复用）；GET 单个不过滤。
	pred := r.client.Group.Query().Where(group.DeletedAtIsNil())
	if q.Name != "" {
		pred = pred.Where(group.NameContainsFold(q.Name))
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	order, err := sortOrder(q, groupSortFields)
	if err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	rows, err := pred.Order(order).Offset(q.Offset).Limit(q.Limit).All(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := make([]*domain.Group, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainGroup(row))
	}
	return out, int64(total), nil
}

func (r *GroupRepo) UpdateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	// price_multiplier 恒写入（PUT 全量替换语义；管理面 PUT 读改写——fetch →
	// 改 name/visibility → 写回，未触及倍率时携带原值自然保留；显式 0 = 免费组）。
	u := r.client.Group.UpdateOneID(g.ID).
		SetName(g.Name).
		SetDescription(g.Description).
		SetVisibility(group.Visibility(g.Visibility)).
		SetPriceMultiplier(g.PriceMultiplier).
		SetProtocolConvert(protocolConvertStrings(g.ProtocolConverts))
	// service_tier_force：非空 → Set 覆盖；空 → Clear（SQL NULL；ent 的 JSON
	// 写入对 nil map 会写 JSON null，所以清空必须走 Clear）。
	if g.ServiceTierForce.IsZero() {
		u = u.ClearServiceTierForce()
	} else {
		u = u.SetServiceTierForce(map[string][]string(g.ServiceTierForce))
	}
	row, err := u.Save(ctx)
	if err != nil {
		if sqlgraph.IsUniqueConstraintError(err) {
			return nil, fmt.Errorf("%w: name=%q", ErrConflict, g.Name)
		}
		return nil, err
	}
	return toDomainGroup(row), nil
}

// DeleteGroup 软删除：deleted_at 置值（行保留留审计；调度器快照按
// deleted_at IS NULL 过滤，GET 单个仍可查已删项）。bulk Update（无 re-SELECT）
// 单语句；0 行命中 = 缺 id → ErrNotFound（与 errMissingID 同格式）。
func (r *GroupRepo) DeleteGroup(ctx context.Context, id int64) error {
	n, err := r.client.Group.Update().Where(group.IDEQ(id)).SetDeletedAt(time.Now()).Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	return nil
}

// LoadGroupsAccounts 全量组→账号快照（调度器启动/定时/全量失效的数据源）。
// 扫描纪律与返回语义见 loadGroupsAccounts；模板作用域是本调用私有的一张表。
func (r *GroupRepo) LoadGroupsAccounts(ctx context.Context) (map[int64][]*domain.Account, error) {
	m, _, err := r.loadGroupsAccounts(ctx, false, nil)
	return m, err
}

// LoadGroupsAccountsFull 与 LoadGroupsAccounts **同一次扫描**，额外返回账号全集
// （含未编组账号）：调度器用它给账号配置权威提供"账号全集"这一份事实。不额外发
// 查询——`all` 就来自组→账号折叠用的同一份账号表扫描结果。
func (r *GroupRepo) LoadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	return r.loadGroupsAccounts(ctx, true, nil)
}

// loadGroupsAccounts 是全量快照的扫描本体（withUniverse 决定是否额外产出账号全集）。
//
// 崩溃修复（实证：847k 组 → 启动 fatal / 运行中静默空结果）：ent
// WithAccounts eager-load 对 m2m 边生成两跳参数化 IN——
//  1. `SELECT account_id, group_id FROM account_groups WHERE group_id IN (全部组 id)`
//  2. `SELECT * FROM accounts WHERE id IN (跳1的账号 id)`
//
// 跳1 参数数 = 组实体数，超过 PG 上限 65535（错误 54001 "too many parameters"）
// 即崩溃；且 ent 邻接跳恒为参数化 IN（无法经分片控制），故本方法弃用 eager-load，
// 改为**全表扫描 + 内存 join**（任务决策：语义允许时改 JOIN）：
//  1. `Account.Query().WithTemplate().All`——账号全表扫描；模板 IN 参数数受
//     模板表实体数约束（管理面小表 压测仅 6 个），非账号规模驱动。
//     模板侧嵌套 WithExt（template_ext 1:1 边缘表）——快照合并
//     StripImageTools 用；ext 的 IN 参数数同为模板实体数约束（同一小表界）。
//  2. `Group.Query().IDs`——组 id 全表扫描（零参数；为无账号组保留空条目——
//     与旧 eager-load 语义一致，调度器 Select 区分"组不存在"与"组无账号"）。
//  3. `SELECT account_id, group_id FROM account_groups`——成员关系全表扫描，
//     零参数。
//  4. `SELECT <ext 投影列>, <账号的 K、E、BPS 凭据代际和出口> FROM account_exts e
//     JOIN accounts a`——账号 ext 全表扫描 + 父行 (K, E) 的**同一次**读 + 内存 join
//     （此后 codex 路由按 Account.Ext 派生 AccountCredential）。(K, E) 与凭据内容必须
//     同一条语句带出：分两次读会得到"旧内容 + 新 K/E"的错配（那条凭据的事件能通过
//     新身份/新判决环境的围栏）。不
//     eager-load 的原因同成员关系：ext 的 FK 是 account_id，eager-load 生成
//     `WHERE account_id IN (全部账号 id)`——参数数 = 账号实体数，>65,535 触顶；
//     全表扫描零参数，与账号全表扫描同一量级带宽。
//  5. `SELECT * FROM proxies WHERE deleted_at IS NULL`——出口代理全表扫描 +
//     内存 join（spec-proxy-pool §4.1：把 `Account.ProxyID` 展开成
//     `Account.Proxy`）。代理是小表（十到百条），见 proxyIndexByID 注释。
//
// 五条语句参数数都与实体数量无关，任何规模（组/账号 >65,535）都不会触顶。
// 结果语义与旧 eager-load 一致：所有组都在 map 中（无账号组为空切片），
// 账号只出现在其所属组且带模板。（唯一窗口差异：组 id 扫描后被并发删除的
// 组不会出现在结果中——见下方白名单守卫；旧 eager-load 同窗口行为。）
func (r *GroupRepo) loadGroupsAccounts(ctx context.Context, withUniverse bool, scope *TemplateLoadScope) (map[int64][]*domain.Account, []*domain.Account, error) {
	if scope == nil {
		// nil = 本次调用私有的一张表（既有调用点/测试的默认语义）。
		scope = NewTemplateLoadScope()
	}
	// 软删除：已删 account/group 不进调度器快照（成员关系白名单守卫同语义）。
	// 模板侧嵌套 WithExt：快照合并 StripImageTools（ext IN 参数数受模板
	// 表实体数约束——同一小表界，见上方注释）；账号侧 ext 不 eager-load
	// （FK=account_id 的 IN 参数数受账号规模驱动——触顶约束，见步骤 4）。
	accs, err := r.client.Account.Query().Where(account.DeletedAtIsNil()).
		WithTemplate(func(q *ent.TemplateQuery) { q.WithExt() }).All(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load groups-accounts (accounts scan): %w", err)
	}
	extByAccount, err := r.accountExtSnapshot(ctx, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("load groups-accounts (account_ext scan): %w", err)
	}
	proxies, err := r.proxyIndexByID(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load groups-accounts (proxy scan): %w", err)
	}
	byID := make(map[int64]*domain.Account, len(accs))
	// 模板作用域（U22 §2.1）：扫描内同 template_id 的账号复用同一枚
	// *domain.Template（Ent 同查询同 ID 同实体，见 toDomainAccountWithTemplateScope）。
	// 作用域由调用方持有：全量构建传一张贯穿全部组，组级失效传一张贯穿整批；
	// nil 已在上方退化为本次调用私有的一张。
	var extMismatches []loadport.ExtCredentialMismatch
	for _, a := range accs {
		d := toDomainAccountWithTemplateScope(a, scope)
		if snap, ok := extByAccount[a.ID]; ok {
			// 凭据内容与 K 来自**同一条**语句（见 accountExtSnapshot）：成对覆盖。
			// BPS 位与模板不一致 ⇒ 该账号跳过（不入快照）、计数、继续装载。
			mismatched, merr := mergeExtSnapshotRow(d, snap)
			if merr != nil {
				return nil, nil, fmt.Errorf("load groups-accounts (account_ext merge, account %d): %w", a.ID, merr)
			}
			if mismatched {
				extMismatches = append(extMismatches, loadport.ExtCredentialMismatch{
					AccountID:    a.ID,
					TemplateType: d.Template.CredentialType,
					ExtType:      snap.extCredentialType,
				})
				continue
			}
		}
		expandAccountProxy(d, proxies)
		byID[a.ID] = d
	}
	r.recordAccountExtMismatches(extMismatches)
	gids, err := r.client.Group.Query().Where(group.DeletedAtIsNil()).IDs(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("load groups-accounts (groups scan): %w", err)
	}
	out := make(map[int64][]*domain.Account, len(gids))
	for _, gid := range gids {
		out[gid] = nil // 无账号组保留空条目（与旧 eager-load 同语义）
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, accountGroupsMembershipSQL, []any{}, rows); err != nil {
		return nil, nil, fmt.Errorf("load groups-accounts (membership scan): %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var accountID, groupID int64
		if err := rows.Scan(&accountID, &groupID); err != nil {
			return nil, nil, fmt.Errorf("load groups-accounts (membership scan): %w", err)
		}
		a, ok := byID[accountID]
		if !ok {
			continue // 成员关系引用已删账号：忽略（与 eager-load 同语义）
		}
		if _, ok := out[groupID]; !ok {
			// 白名单守卫：组 id 扫描后被并发删除的组不留幽灵条目——
			// 否则 buildSnapshots 会把幽灵组建成真实组，且其账号的共享
			// 实例可能以幽灵组为 gid（与 eager-load 同语义：邻接查询按
			// 已取组 id 过滤，未知父组被 ent 丢弃）。
			continue
		}
		out[groupID] = append(out[groupID], a)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("load groups-accounts (membership scan): %w", err)
	}
	if !withUniverse {
		return out, nil, nil
	}
	// 账号全集 = 本次账号表扫描的全部行（未编组的也在 byID 里）：不额外发查询。
	all := make([]*domain.Account, 0, len(byID))
	for _, a := range byID {
		all = append(all, a)
	}
	return out, all, nil
}

// compileStalenessSQL is the single §9-A1 read-only aggregate pass: one
// statement, nine scalar subqueries, no new columns/tables/keys/indexes
// (schema frozen). Soft deletes mirror the snapshot inclusion (deleted_at IS
// NULL); membership/ext rows are count-only. Known limit: an exact membership
// swap (remove one, add one — same COUNT) is probe-invisible; membership moves
// always ride NOTIFY → InvalidateGroup in-app, and disconnect gaps ride
// reconnect FullRefresh, so the probe stays a backstop, never the primary
// carrier. Freshness maxima ride
// MAX(updated_at) on exactly the three tables whose ent schemas maintain it
// (account.go:36, group.go:29, template.go:26 — UpdateDefault(time.Now), so
// every ent write path bumps it, including the writes that change account
// content WITHOUT bumping lifecycle_revision (the runtime failure verb, and
// out-of-band direct-DB edits). The other
// two tables have no maintained timestamp — verified, not assumed: account_groups
// is an ent m2m edge table (no schema file, no time columns; edge rows are
// immutable (account_id, group_id) pairs — insert/delete only, so COUNT is
// complete and every move additionally rides NOTIFY → InvalidateGroup in-app);
// account_exts carries no time columns at all (account_ext.go:23-44); COUNT
// covers ext insert/delete, and **service (admin) ext writes** co-bump the
// parent account's lifecycle_revision in the same transaction
// (ext_codex_repo.go), so those content edits are rev-covered. The one
// deliberate exception is the **SDK self-refresh** (WriteOAuthRotationCAS):
// rotation is identity-neutral by design (docs/admin-api.md: advancing K would
// make admin If-Match/failure fences misread and turn the backstop into a
// per-tick full scan), it only locks the parent row and never advances C/K —
// so the probe tuple **cannot see a rotation**, and every rotation is
// invisible to this SQL. Credential convergence therefore rides NOTIFY only:
// the writer publishes `Change{Groups}` (sdkbridge rotateWriteback →
// GetAccountGroups → PublishGroups), other instances reload the group, and a
// lost notification is bounded by the listener's reconnect FullRefresh — not
// by this backstop. Do NOT claim here that "every ext write bumps the parent
// lifecycle_revision": that is false for rotation, and believing it is exactly
// how a stale credential becomes permanent.
// COALESCE pins empty tables to epoch
// (never NULL — the tuple must compare exact).
const compileStalenessSQL = `SELECT` +
	` (SELECT COUNT(*) FROM accounts WHERE deleted_at IS NULL),` +
	` (SELECT COALESCE(MAX(lifecycle_revision), 0) FROM accounts WHERE deleted_at IS NULL),` +
	` (SELECT COALESCE(MAX(updated_at), 'epoch'::timestamptz) FROM accounts WHERE deleted_at IS NULL),` +
	` (SELECT COUNT(*) FROM groups WHERE deleted_at IS NULL),` +
	` (SELECT COALESCE(MAX(updated_at), 'epoch'::timestamptz) FROM groups WHERE deleted_at IS NULL),` +
	` (SELECT COUNT(*) FROM templates WHERE deleted_at IS NULL),` +
	` (SELECT COALESCE(MAX(updated_at), 'epoch'::timestamptz) FROM templates WHERE deleted_at IS NULL),` +
	` (SELECT COUNT(*) FROM account_groups),` +
	` (SELECT COUNT(*) FROM account_exts)`

// CompileStalenessSnapshot runs the §9-A1 probe tuple (counts + freshness
// maxima) for the scheduler backstop. Colocated with LoadGroupsAccounts: same
// tables, same driver-seam convention (zero IN parameters — the 65,535
// discipline), same soft-delete predicates. The scheduler consumes the tuple
// only — no SQL, no pool ever enters the lane.
func (r *GroupRepo) CompileStalenessSnapshot(ctx context.Context) (domain.CompileStaleness, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, compileStalenessSQL, []any{}, rows); err != nil {
		return domain.CompileStaleness{}, fmt.Errorf("compile staleness snapshot: %w", err)
	}
	defer rows.Close()
	var out domain.CompileStaleness
	var accountsUpdated, groupsUpdated, templatesUpdated time.Time
	if !rows.Next() {
		return domain.CompileStaleness{}, fmt.Errorf("compile staleness snapshot: no rows")
	}
	if err := rows.Scan(&out.Accounts, &out.MaxLifecycleRevision, &accountsUpdated,
		&out.Groups, &groupsUpdated, &out.Templates, &templatesUpdated,
		&out.Memberships, &out.Exts); err != nil {
		return domain.CompileStaleness{}, fmt.Errorf("compile staleness snapshot (scan): %w", err)
	}
	if err := rows.Err(); err != nil {
		return domain.CompileStaleness{}, fmt.Errorf("compile staleness snapshot: %w", err)
	}
	out.AccountsUpdatedAtNano = accountsUpdated.UnixNano()
	out.GroupsUpdatedAtNano = groupsUpdated.UnixNano()
	out.TemplatesUpdatedAtNano = templatesUpdated.UnixNano()
	return out, nil
}

// LoadGroupMultipliers 全量组倍率快照（id → 万分数；groups.price_multiplier
// NOT NULL 默认 10000——每行都有值；billing.Balances.Reload 调用）。独立方法
// 不并入 LoadGroupsAccounts（后者是账号路由快照，语义/带宽不同）。
func (r *GroupRepo) LoadGroupMultipliers(ctx context.Context) (map[int64]int, error) {
	rows, err := r.client.Group.Query().Select(group.FieldID, group.FieldPriceMultiplier).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(rows))
	for _, row := range rows {
		out[row.ID] = row.PriceMultiplier
	}
	return out, nil
}

// LoadAssignmentMultipliers 全量用户-组专属倍率快照（(user_id, group_id) →
// 万分数；仅 group_assignments.price_multiplier 非 NULL 行——缺失 = 未设置 →
// 用组倍率；billing.Balances.Reload/ReloadMultipliers 调用 修正：用户
// 专属倍率按组挂载）。
func (r *GroupRepo) LoadAssignmentMultipliers(ctx context.Context) (map[domain.AssignmentKey]int, error) {
	rows, err := r.client.GroupAssignment.Query().
		Where(groupassignment.PriceMultiplierNotNil()).
		Select(groupassignment.FieldUserID, groupassignment.FieldGroupID, groupassignment.FieldPriceMultiplier).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[domain.AssignmentKey]int, len(rows))
	for _, row := range rows {
		if row.PriceMultiplier == nil {
			continue // 非 NULL 谓词兜底（Select 子集查询仍可能带 nil？不——谓词已过滤，防御）
		}
		out[domain.AssignmentKey{UserID: row.UserID, GroupID: row.GroupID}] = *row.PriceMultiplier
	}
	return out, nil
}

// accountExtSnapshot 快照装载面的 ext 读（**一条**语句）：凭据内容（ext 列）与
// 来源代际 (K, E)（父账号行的 identity_revision / failure_epoch）来自同一次读，
// 因此快照里的一组"凭据 + K + E"永远属于同一个版本——分两次读会读出"旧内容 +
// 新 K/E"，那条凭据的事件就能通过新身份/新判决环境的围栏。
//
// groupID = 0 读全量（与旧的全表扫描同义）；非 0 只读该组的账号（组级定向重载，
// 不做全表扫描）。两种情形都是零 IN 参数：参数数不随账号规模增长（PG 65,535 上限
// 约束见 loadGroupsAccounts 顶部）。
func (r *GroupRepo) accountExtSnapshot(ctx context.Context, groupID int64) (map[int64]accountExtSnapshotRow, error) {
	query := `SELECT ` + accountExtProjectionColumns + `, a.identity_revision, a.failure_epoch, a.bps_auth_epoch,
       a.lifecycle_revision, a.proxy_id, a.additional_proxy_ids, e.xmin::text::bigint
FROM account_exts e JOIN accounts a ON a.id = e.account_id`
	args := []any{}
	if groupID != 0 {
		args = append(args, groupID)
		query += ` WHERE a.deleted_at IS NULL AND EXISTS (
	SELECT 1 FROM account_groups ag WHERE ag.account_id = a.id AND ag.group_id = $1)`
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	defer rows.Close() // nolint:errcheck // Rows.Err reports iteration failures.
	out := make(map[int64]accountExtSnapshotRow)
	for rows.Next() {
		row, err := scanAccountExtRevision(rows)
		if err != nil {
			return nil, err
		}
		out[row.ext.AccountID] = *row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// accountExtSnapshotRow 一行 ext 投影与和它同一次读出的父行 (K, E)，外加投影所需
// 的两个原料：ext 行自己的凭据类型（身份投影分支的兜底输入）与已解码的 identity
// envelope（投影推迟到合并点，见 mergeExtSnapshotRow）。
type accountExtSnapshotRow struct {
	ext                *domain.AccountExt
	extCredentialType  credential.Type
	env                *domain.IdentityEnvelope
	identityRevision   int64
	failureEpoch       int64
	bpsAuthEpoch       int64
	lifecycleRevision  int64
	proxyID            *int64
	additionalProxyIDs []int64
}

// mergeExtSnapshotRow 把一行 ext 快照合并进 domain 账号——两个合并点
// （loadGroupsAccounts / LoadGroupAccountsScoped）共用的**唯一**实现。
//
// mismatched=true 表示该行 BPS 位与模板不一致：调用方必须跳过该账号（不赋 Ext、
// 不覆盖 IdentityRevision、不放进快照），计数后继续装载。其余投影错误原样上抛
// （坏 jsonb / BPS profile 结构性损坏仍是装载失败——既有语义不变）。
func mergeExtSnapshotRow(d *domain.Account, row accountExtSnapshotRow) (mismatched bool, err error) {
	// 首次读取的归属、模板等配置受 C 保护。跨版本不能把旧归属与新私池拼成快照。
	if d.LifecycleRevision != row.lifecycleRevision {
		return false, ErrStaleRevision
	}
	if d.Template == nil {
		return false, fmt.Errorf("account_id=%d: account_ext row without template", row.ext.AccountID)
	}
	if err := projectExtIdentity(row.ext, row.env, &d.Template.CredentialType); err != nil {
		if errors.Is(err, ErrCredentialTypeMismatch) {
			return true, nil
		}
		return false, err
	}
	// 两次扫描之间可能刚发生改绑。出口、凭据、(K, E) 和持久凭据代际必须同源。
	d.Ext = row.ext
	d.IdentityRevision = row.identityRevision
	d.FailureEpoch = row.failureEpoch
	d.BPSAuthEpoch = row.bpsAuthEpoch
	d.ProxyID, d.AdditionalProxyIDs = row.proxyID, row.additionalProxyIDs
	return false, nil
}

// LastAccountExtMismatches 报告**最近一次**装载中被跳过的损坏账号（每次装载
// 覆盖，不累加、不 drain；成功装载为空 ⇒ 空）。调度器按需断言本能力接口，
// 非空时记 ERROR，不拒发布。
func (r *GroupRepo) LastAccountExtMismatches() []loadport.ExtCredentialMismatch {
	r.mismatchMu.Lock()
	defer r.mismatchMu.Unlock()
	return append([]loadport.ExtCredentialMismatch(nil), r.lastMismatches...)
}

// recordAccountExtMismatches 发布本次装载的错配名单（排序后保存，日志与用例不必
// 依赖扫描顺序）。
func (r *GroupRepo) recordAccountExtMismatches(rows []loadport.ExtCredentialMismatch) {
	slices.SortFunc(rows, func(a, b loadport.ExtCredentialMismatch) int { return cmp.Compare(a.AccountID, b.AccountID) })
	r.mismatchMu.Lock()
	r.lastMismatches = rows
	r.mismatchMu.Unlock()
}

// LoadGroupAccounts 单组账号（组级定向重载数据源）。崩溃修复：旧实现
// `QueryAccounts()` 的 m2m 邻接跳生成 `WHERE id IN (该组全部账号 id)`——
// 单组账号数 >65,535 即超 PG 参数上限。改用 EXISTS 谓词
// `HasGroupsWith(group.IDEQ(groupID))`：ent 生成
// `WHERE accounts.id IN (SELECT ag.account_id FROM account_groups ag JOIN
// groups g ON ag.group_id = g.id WHERE g.id = $1)`——外层 IN 是子查询
// （非参数列表），语句参数数恒为 1（+ 模板 IN，受模板表实体数约束）。
// 返回无序（调用方构建快照/路由，不依赖顺序）。
// 模板作用域是本调用私有的一张表（同组内同模板共享一枚指针）；需要跟整批失效共享
// 时用 LoadGroupAccountsScoped。
func (r *GroupRepo) LoadGroupAccounts(ctx context.Context, groupID int64) ([]*domain.Account, error) {
	return r.LoadGroupAccountsScoped(ctx, groupID, nil)
}

// LoadGroupAccountsScoped 与 LoadGroupAccounts 相同，但模板共享由**调用方提供**的
// 作用域承载：一次组级失效批次传一张，串联该批每个受影响组的载入（U22 §2.1）。
// 不这样做的话，"同模板跨组"会退化成每组一份指针，后续按指针键的摘要缓存就只能
// 做到"每组每模板一次"。scope 为 nil 时与 LoadGroupAccounts 完全等价。
func (r *GroupRepo) LoadGroupAccountsScoped(ctx context.Context, groupID int64, scope *TemplateLoadScope) ([]*domain.Account, error) {
	if scope == nil {
		scope = NewTemplateLoadScope()
	}
	// 软删除：已删 account 不进调度器快照（与 LoadGroupsAccounts 同语义）。
	// 账号侧 ext 同触顶约束（单组账号 >65,535）：不 eager-load，按组定向取
	// （EXISTS 子查询，参数数恒为 1）；ext 与父行 K 在同一条语句里读出
	// （见 accountExtSnapshot），不做全表扫描（组级定向重载语义）。
	accs, err := r.client.Account.Query().
		Where(account.DeletedAtIsNil(), account.HasGroupsWith(group.IDEQ(groupID))).
		WithTemplate(func(q *ent.TemplateQuery) { q.WithExt() }). // ext 边快照合并 StripImageTools
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load group accounts (group %d): %w", groupID, err)
	}
	extByAccount, err := r.accountExtSnapshot(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("load group accounts (account_ext scan, group %d): %w", groupID, err)
	}
	out := make([]*domain.Account, 0, len(accs))
	proxies, err := r.proxyIndexByID(ctx)
	if err != nil {
		return nil, fmt.Errorf("load group accounts (proxy scan, group %d): %w", groupID, err)
	}
	var extMismatches []loadport.ExtCredentialMismatch
	for _, a := range accs {
		d := toDomainAccountWithTemplateScope(a, scope)
		if snap, ok := extByAccount[a.ID]; ok {
			// 凭据内容与 K 来自同一条语句（见 accountExtSnapshot）。BPS 位与模板
			// 不一致 ⇒ 该账号跳过、计数，组装载照常成功。
			mismatched, merr := mergeExtSnapshotRow(d, snap)
			if merr != nil {
				return nil, fmt.Errorf("load group accounts (account_ext merge, group %d, account %d): %w", groupID, a.ID, merr)
			}
			if mismatched {
				extMismatches = append(extMismatches, loadport.ExtCredentialMismatch{
					AccountID:    a.ID,
					TemplateType: d.Template.CredentialType,
					ExtType:      snap.extCredentialType,
				})
				continue
			}
		}
		expandAccountProxy(d, proxies)
		out = append(out, d)
	}
	r.recordAccountExtMismatches(extMismatches)
	return out, nil
}

// repoBatch 是一次载入批次的会话：**唯一**持有的状态是一张模板作用域，它由本会话
// 创建、本会话独占、本会话消亡。批次 = 一次 NewBatch() 到它被丢弃。
//
// 为什么必须是独立类型而不是让 *GroupRepo 自己实现 LoadGroup：GroupRepo 是长生命周期
// 单例（进程级装配一次），把 scope 挂上去就是"跨批次复用一张表"——模板内容改动不生效，
// 且旧模板对象存活期被无限拉长。
type repoBatch struct {
	repo *GroupRepo
	// scope 是本批次的模板表（TemplateLoadScope 本身不动：类型、字段、Hits/Misses 全留，
	// 它们是 mapping_template_share_internal_test.go 的观测面）。
	// 生命周期 = 本对象；nil 不允许（NewBatch 保证非 nil）。
	scope *TemplateLoadScope
}

// LoadGroup 装载单组账号，模板共享走**本批次**的作用域。
//
// 委托 LoadGroupAccountsScoped 而不是自己再写一遍扫描：那条路径同时负责
// recordAccountExtMismatches（本文件末尾），调度的 AccountExtMismatchSource 观测面
// 靠它；另起一条装载会让"被跳过的损坏账号"在批次路径上静默消失。
func (b *repoBatch) LoadGroup(ctx context.Context, groupID int64) ([]*domain.Account, error) {
	return b.repo.LoadGroupAccountsScoped(ctx, groupID, b.scope)
}

// NewBatch 开一次载入批次。返回类型**逐字**是 loadport.GroupAccountBatch ——
// Go 的方法返回类型不协变：写成 `*repoBatch` 时本方法**不满足** loadport.BatchedGroupLoader
// （返回值类型必须完全相同），会退化成"看起来实现了、能力断言永远失败"的静默降级。
//
// 每次调用新建一张空作用域：批次的模板表必须跨批次独立（跨批次复用会让上一轮的模板
// 对象漏进新快照）。
func (r *GroupRepo) NewBatch() loadport.GroupAccountBatch {
	return &repoBatch{repo: r, scope: NewTemplateLoadScope()}
}

// 两条能力断言：本条与 cmd/server 的装配侧断言互为镜像。改坏 NewBatch 的返回类型时
// **本行**先编译失败（断言与声明同包），装配侧那行则钉住"真的交给调度器的是这个实现"。
var (
	_ loadport.BatchedGroupLoader = (*GroupRepo)(nil)
	_ loadport.GroupAccountBatch  = (*repoBatch)(nil)
)

// proxyIndexByID 全表扫 proxy（未软删）→ id 索引，供快照装载把 `Account.ProxyID`
// 展开成 `Account.Proxy`（spec-proxy-pool §4.1）。
//
// **全表扫描是安全的**：`LoadGroupsAccounts` 上方那些「触顶」顾虑只针对与账号同
// 规模的表（`account_ext` 的 FK 是 account_id，参数数随账号规模增长；`account_groups`
// 同理）。代理是小表（十到百条），全表扫描零参数、与账号数无关；用
// `WHERE id IN (...)` 反而把参数数绑到代理数上，且要先收集 id——没有收益。
//
// 失败即返回错误（不降级成空索引）：空索引会让每条"已绑定"账号的展开值都是 nil，
// 于是 `routable` 恒 false——一次装载错误被放大成**整批出口中断**，而它在运行期与
// "代理真的被删掉了"完全不可区分。这里 fail-closed 恰好意味着**不能**降级：降级不会
// 退化成直连（"绑定但查不到"永远不路由），只会把一次错变成一片不可用。
func (r *GroupRepo) proxyIndexByID(ctx context.Context) (func(int64) *domain.Proxy, error) {
	rows, err := r.client.Proxy.Query().Where(proxy.DeletedAtIsNil()).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*domain.Proxy, len(rows))
	for _, row := range rows {
		p := toDomainProxy(row)
		out[p.ID] = &p
	}
	return func(id int64) *domain.Proxy { return out[id] }, nil
}

// 按真实绑定顺序展开，缺失或隐藏保留 nil 槽。装载不挑可用项，更不改写损坏的 ID。
func expandAccountProxy(d *domain.Account, lookup func(int64) *domain.Proxy) {
	if d == nil {
		return
	}
	if d.ProxyID != nil {
		d.Proxy = lookup(*d.ProxyID)
	}
	if len(d.AdditionalProxyIDs) > 0 {
		d.AdditionalProxies = make([]*domain.Proxy, len(d.AdditionalProxyIDs))
		for i, id := range d.AdditionalProxyIDs {
			d.AdditionalProxies[i] = lookup(id)
		}
	}
}
