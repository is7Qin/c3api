// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// org_repo.go 是组织政策轴（spec 2026-12-12-org-shared-balance P1）的持久面：
// 组织身份 / 成员 / 组织级分组授予 + 两个装载器。
//
// **raw SQL，无 ent 实体。** 理由与 0007/0009 同款：三张表是手写迁移 0017 建的
// （引 ent schema 要重生成冻结的 0001，见该迁移文件头），而 `cmd.server` 的
// 装配与 billing 的装载都只经 repository 的窄接口，不需要 ent 构建器。
//
// 事务边界：
//   - 读（ListOrganizations / GetOrganization / ListOrgMembers /
//     ListOrgGroupAssignments）与两个装载器走常驻 repo；
//   - **替换写**（ReplaceOrgMembers / ReplaceOrgGroupAssignments）只暴露在
//     TxStore 面：service 在 WithTx 闭包里调用，替换的「删不在列表的行 + upsert
//     列表行」与成员/角色改写同事务（先例 service.applyGroupAssignments）。
//     repository 不自开事务。
//
// 装载 SQL 的形状是**冻结**的（spec §10）：成员装载用**内连接**（成员行必然有
// 组织行，内连接合法且能把 org_status 折进一行）；授予装载读全表、NULL 在 Go 侧
// 折成「未设置」（缺失 = 回退组倍率）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
)

// orgColumns 是组织行列序的**唯一**清单（SELECT 与 RETURNING 共用；单表语句里
// 无前缀列名照样解析）。与 scanOrganization 逐列对应——加列/改序只许改这里
// （R2 P2-4：旧实现有三份同形清单）。
const orgColumns = `id, name, status, created_by, created_at, updated_at`

// OrgRepo 组织政策轴持久面（raw SQL：无 ent 实体，见文件头）。
type OrgRepo struct {
	// driver 为 raw SQL 入口（dialect.Driver；WithTx 内为 txDriver，替换写因此与
	// 调用方事务同连接）。
	driver dialect.Driver
	// client 是 ent 客户端（WithTx 内为 tx client）。org 面本身是 raw SQL，**唯一**
	// 用途是 P4 转账双分录的用户侧 `balance_logs` 行：那必须与 users.balance 变更
	// 同事务，且 balance_logs 的写入语义（created_at 等）仍只经 ent 构建器一处
	// （先例 repository.BalanceLogRepo）。nil = 测试构造的裸 OrgRepo（转账报装配错误）。
	client *ent.Client
}

// --- 读面（常驻 repo） ---

// ListOrganizations 全量组织（id 升序）。
//
// **无调用点**：管理面列表/分页只走 `ListOrganizationsPage`（service 也只调后者；
// `OrgPolicyStore` 已删去本方法的声明）。保留本方法是因为冻结的 `Repository` 门面
// （repository.go:1379-1381）仍转发到这里，而 repository.go 不在本单允许路径内
// ⇒ 签名不动、内部委托分页版（无筛选 + 缺省 limit，见 ListOrganizationsPage）。
func (r *OrgRepo) ListOrganizations(ctx context.Context) ([]*domain.Organization, error) {
	orgs, _, err := r.ListOrganizationsPage(ctx, "", nil, 0, 0)
	return orgs, err
}

// orgSearchPattern 把用户搜索词包成 `%词%` 的 LIKE 模式，转义 `\` / `%` / `_`
// （org-admin-completeness S2/S3）。
//
// **必须转义**：不转义时用户输入 `%` 就是「匹配一切」（看似能用的假筛选），
// `_` 是单字符通配（搜 `a_b` 会命中 `axb`）——两者都不是 bug 的可见形态，
// 只会让搜索结果与「以为筛了」不一致。三处 ILIKE（组织名 / 成员邮箱 / roster）
// 共用本函数，禁止各写一份（转义写漏一处就是该处静默失效）。
//
// **每处 ILIKE 都显式写 `ESCAPE '\'`**（本文件 orgListWhere 的两处与
// org_owner_repo.go 的 roster 两处已统一，P6 F5）：PG 的 LIKE 缺省转义符当前就是
// `\`，两者语义等价；显式写出来是契约——转义符是模式构造器（本函数）与 SQL 之间的
// 约定，靠「缺省值恰好是反斜杠」隐式成立，后人改模式构造器或连接参数时就静默失配。
//
// 词首尾的 `%` 是我们的通配（子串搜索），用户输入里的 `%` 被转义成字面量。
func orgSearchPattern(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(q) + 2)
	b.WriteByte('%')
	for _, r := range q {
		switch r {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('%')
	return b.String()
}

// orgListWhere 管理面组织列表的**唯一** WHERE 构造器（items 与 total 共用 ⇒ 单一
// 事实源，禁止两处各写一份——两份分叉会让 total 与列表不一致而无人发现）。
//
// 谓词：
//   - `pattern`（非空时）：`o.name ILIKE pattern` **或** 存在成员/owner 邮箱命中
//     （`EXISTS(org_members JOIN users ...)`；**owner 也是成员行** ⇒ 一条 EXISTS
//     同时覆盖 owner 邮箱与成员邮箱，不需要第二个子查询）；两处 ILIKE 都显式带
//     `ESCAPE '\'`（与 orgSearchPattern 的转义约定成对出现，见其注释）；
//   - `status`（非 nil）：`o.status = ?`（非法值在 service 层就已是 400，不会到这里）。
//
// 返回 SQL 片段与已用参数（调用方继续往后追加参数，从 len(args)+1 开始编号）。
func orgListWhere(search string, status *domain.OrgStatus) (string, []any) {
	conds := make([]string, 0, 2)
	args := make([]any, 0, 2)
	if pattern := orgSearchPattern(search); pattern != "" {
		args = append(args, pattern)
		conds = append(conds, fmt.Sprintf(`(o.name ILIKE $%[1]d ESCAPE '\'
			OR EXISTS (SELECT 1 FROM public.org_members m
			             JOIN public.users u ON u.id = m.user_id
			            WHERE m.org_id = o.id AND u.email ILIKE $%[1]d ESCAPE '\'))`, len(args)))
	}
	if status != nil {
		args = append(args, string(*status))
		conds = append(conds, fmt.Sprintf("o.status = $%d", len(args)))
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// orgListDefaultLimit 管理面组织列表的缺省每页条数（与 openapi `limit` 的缺省 50
// 一致，与 service.orgListDefaultLimit 同值）。只在 repository 这一层兜 `limit <= 0`：
// 不兜时 SQL 不带 LIMIT，会把整张 organizations 表无界返回。
const orgListDefaultLimit = 50

// ListOrganizationsPage 管理面组织列表当前页 + 满足筛选条件的总数
// （GET /api/admin/organizations，org-admin-completeness S2）。
//
// `search` 同时匹配组织名与成员/owner 邮箱（见 orgListWhere）；`limit <= 0` 取缺省
// 50（openapi 缺省；service 恒给 [1,200] 的钳制值，这里是 repository 层的无界兜底）。
// 两条语句用**同一个** WHERE 构造器 —— total 与 items 同行集是契约，不是巧合。
func (r *OrgRepo) ListOrganizationsPage(ctx context.Context, search string, status *domain.OrgStatus, limit, offset int) ([]*domain.Organization, int64, error) {
	where, whereArgs := orgListWhere(search, status)
	if limit <= 0 {
		limit = orgListDefaultLimit
	}
	// items 与 total **共享 whereArgs**（单一事实源）：只在 items 的副本上追加
	// LIMIT/OFFSET，total 用原切片 —— 手抄两份 WHERE 会分叉，这里连抄的机会都没有。
	//
	// 为什么是**两次往返**而不是 `COUNT(*) OVER ()` 单语句（P6 F4 评估后保留现状）：
	// 窗口函数的值只存在于**返回的行**上——OFFSET 越过末行时结果集为空，窗口列连同
	// total 一起消失，只能读成 0，而真实 total 可能 > 0（管理台翻到末页后再删行/改
	// 筛选即命中，页面会把「有数据」错报成空态）。要单语句又保住空页 total 得再套
	// CTE/LEFT JOIN，复杂度换不来一次往返；这里两条语句共用同一个 WHERE 构造器与
	// 同一份参数，同行集仍是契约。回归锚：TestAdminOrganizationSearchA5 的越界 offset
	// 断言（items 空、total 不归零）。
	itemArgs := append(append([]any{}, whereArgs...), limit, offset)
	query := `SELECT ` + orgColumns + ` FROM public.organizations o` + where + ` ORDER BY o.id` +
		fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(itemArgs)-1, len(itemArgs))
	rows, err := r.query(ctx, query, itemArgs)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]*domain.Organization, 0, 8)
	for rows.Next() {
		org, err := scanOrganization(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, org)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	countRows, err := r.query(ctx,
		`SELECT COUNT(*)::bigint FROM public.organizations o`+where, whereArgs)
	if err != nil {
		return nil, 0, err
	}
	defer countRows.Close()
	var total int64
	if countRows.Next() {
		if err := countRows.Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	if err := countRows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// GetOrganization 单个组织；缺失 → ErrNotFound（service 映射 404）。
func (r *OrgRepo) GetOrganization(ctx context.Context, id int64) (*domain.Organization, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgColumns+` FROM public.organizations o WHERE o.id = $1`, []any{id})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: organization id=%d", ErrNotFound, id)
	}
	return scanOrganization(rows)
}

// ListOrgMembers 组织成员（含 removed 行——管理面回显要看到「谁曾被移除」的
// 事实，倍率装载则只认 active）。owner 排前，其余按 user_id。
func (r *OrgRepo) ListOrgMembers(ctx context.Context, orgID int64) ([]*domain.OrgMember, error) {
	rows, err := r.query(ctx,
		`SELECT m.org_id, m.user_id, m.role, m.status, m.created_at, m.updated_at
		 FROM public.org_members m WHERE m.org_id = $1
		 ORDER BY (m.role = 'owner' AND m.status = 'active') DESC, m.user_id`, []any{orgID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.OrgMember, 0, 8)
	for rows.Next() {
		var m domain.OrgMember
		if err := rows.Scan(&m.OrgID, &m.UserID, &m.Role, &m.Status, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// ListOrgGroupAssignments 组织级分组授予（group_id 升序；NULL 倍率原样带回 =
// 授予可见性但不改价格）。
//
// **只返回活组的行**（`g.deleted_at IS NULL`）：写面 normalizeOrgAssignments 对
// 软删组返 400（引用必须存在的同一判据）。若读面把软删组的存量行原样回显，编辑器
// 整份回写就会撞写面校验 ⇒ 该组织的授予**永远存不了**（读写不对称死环）。返回集
// 与写面资格同判据是这条读的**契约**，不是性能过滤。
//
// **软删组的存量行不删**：它们仍留在 org_group_assignments 里（审计/P3 对账需要）。
// ReplaceOrgGroupAssignments 的撤销差集正是本方法的返回集 ⇒ 不可见的行不在 `cur`
// 里、不会被 DELETE。**不要**为了对账/回显在这里加第二份「不过滤」的读：差集一旦
// 用全量行，下一次保存就会静默删掉历史授予行。
func (r *OrgRepo) ListOrgGroupAssignments(ctx context.Context, orgID int64) ([]*domain.OrgGroupAssignment, error) {
	rows, err := r.query(ctx,
		`SELECT a.org_id, a.group_id, a.price_multiplier, a.created_at, a.updated_at
		 FROM public.org_group_assignments a
		 JOIN public."groups" g ON g.id = a.group_id
		 WHERE a.org_id = $1 AND g.deleted_at IS NULL ORDER BY a.group_id`, []any{orgID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.OrgGroupAssignment, 0, 8)
	for rows.Next() {
		var (
			a    domain.OrgGroupAssignment
			mult sql.NullInt64
		)
		if err := rows.Scan(&a.OrgID, &a.GroupID, &mult, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		a.PriceMultiplier = nullInt64IntPtr(mult)
		out = append(out, &a)
	}
	return out, rows.Err()
}

// CreateOrganizationForOwner 用户自建组织（POST /api/user/me/org，
// org-admin-completeness S1）：**单条数据修改 CTE** 一次往返完成四件事 ——
// `organizations` + `org_wallets` + `org_members(role='owner')` +
// `org_audit_log(action='org_create')`。
//
// # 为什么是**新方法**而不是就地扩 CreateOrganization
//
// 管理面的 `CreateOrganization` 语义是「建一个空壳组织、created_by 只做记录、
// **不做鉴权**」（见 service.CreateOrganization 的注释）。就地扩 CTE 会让
// platform_admin 每次建组织都写一条 `org_members(user_id=created_by, role='owner')`：
// `org_members_active_user` 会把该 admin 锁死在**单组织**上（第二次建组织 23505），
// 管理面当场不可用。所以两条语义各占一个方法，admin 那条**零变化**。
//
// # 为什么是单语句（不是多语句事务）
//
// 四个 INSERT 之间没有读-判-写依赖（owner 资格判据是**部分唯一索引**
// `org_members_active_user`，并发时由 PG 拒绝而不是应用层检查）。单语句天然原子：
// 不会留下「建了组织但没有钱包/没有 owner/没有审计」的中间态（那些都是 P3 定义
// 的幽灵态）。**因此不需要 TxStore 原语**，也不参与 K7′ 锁序族（无自有行锁）。
//
// # 第三处 `org_audit_log` 写点（SQL 直写，不走 InsertOrgAudit）
//
// 全仓 `org_audit_log` SQL 写点共三处：`org_invites_repo.go` 的 `InsertOrgAudit`
// （邀请 + `org_owner_repo.go` 的资金/成员动作都经它，自带 `Action.Valid()`）；
// `org_owner_repo.go` 的 `PatchOrganizationAudited` CTE 直写（`org_patch`，原语自己
// 先跑 `if !action.Valid()`）；本方法 CTE 的 `aud` 是**第三处**——单语句里没有事务
// 与 repo 调用点，只能 `INSERT INTO public.org_audit_log` 直写。因此 `action` 传的
// 是**编译期常量** `domain.OrgAuditActionOrgCreate`，**不经过** `Action.Valid()`
// 形状校验（三处里唯一不过校验的）：常量拼错/大写/超长不会在 Go 里被拦，只会在
// 写库时撞列的形状 CHECK（`^[a-z_]{1,32}$`）。所以这个常量由
// `domain.TestOrgAuditActionVocabularyShape` 用 `Valid()` 钉住；新增直写写点照此补测试。
//
// # 两个开关默认值是**本单裁决**，不是列默认值
//
// `org_members.use_org_balance` / `fallback_personal` 的列默认是 `false/false`
// （0019），但自建组织的 owner 必须**显式**写 `true/true`：`use_org_balance=false`
// 会让创建者在 `billing.ResolvePayer` 里立刻走个人余额（新建的组织钱包恒为 0，
// 「我建的组织用不了组织的钱」是反直觉的默认）。
//
// # 失败面
//
// 已有 active 成员资格 ⇒ `org_members_active_user` 23505 ⇒ `orgWriteErr` 折
// ErrConflict（service → 409，不是 500）；users 行不存在 ⇒ 23503 ⇒ 同折
// ErrConflict（调用方身份来自鉴权面，这只能是接线错误）。
func (r *OrgRepo) CreateOrganizationForOwner(ctx context.Context, name string, ownerUserID int64) (*domain.Organization, error) {
	rows, err := r.query(ctx,
		`WITH org AS (
			INSERT INTO public.organizations (name, created_by) VALUES ($1, $2)
			RETURNING `+orgColumns+`),
		 wallet AS (
			INSERT INTO public.org_wallets (org_id) SELECT id FROM org
			RETURNING org_id),
		 member AS (
			INSERT INTO public.org_members (org_id, user_id, role, status, use_org_balance, fallback_personal)
			SELECT o.id, $2, 'owner', 'active', true, true FROM org o
			RETURNING org_id),
		 aud AS (
			INSERT INTO public.org_audit_log (org_id, actor_id, action)
			SELECT o.id, $2, $3 FROM org o
			RETURNING org_id)
		 SELECT `+orgColumns+` FROM org
		 JOIN wallet w ON w.org_id = org.id
		 JOIN member m ON m.org_id = org.id
		 JOIN aud a ON a.org_id = org.id`,
		[]any{name, ownerUserID, string(domain.OrgAuditActionOrgCreate)})
	if err != nil {
		return nil, orgWriteErr("create organization for owner", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("create organization for owner: %w", err)
		}
		return nil, fmt.Errorf("create organization for owner: no row returned")
	}
	org, err := scanOrganization(rows)
	if err != nil {
		return nil, fmt.Errorf("create organization for owner: %w", err)
	}
	return org, nil
}

// --- 写面（单语句，常驻 repo） ---

// CreateOrganization 建组织（name 不唯一）。返回持久化行（id/时间戳由 DB 给）。
//
// **钱包行必须与组织行同事务**（spec §4.4「钱包行恒存在」）：单条数据修改 CTE
// 把 `INSERT organizations` 与 `INSERT org_wallets` 做成原子语句——分成两条语句
// 会留下「建了组织但没有钱包」的窗口（结算侧幽灵、ResolvePayer 无钱包 ⇒ 组织
// 拒付），而幽灵在 P3 被定义成「只剩数据损坏一种可能」，不能由正常建组织造出来。
// CTE `wallet` 被终 SELECT 引用（同语句执行，不依赖「未被引用的 DML CTE 也会执行」
// 这条隐式语义）。
func (r *OrgRepo) CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error) {
	rows, err := r.query(ctx,
		`WITH org AS (
			INSERT INTO public.organizations (name, created_by) VALUES ($1, $2)
			RETURNING `+orgColumns+`),
		 wallet AS (
			INSERT INTO public.org_wallets (org_id) SELECT id FROM org
			RETURNING org_id)
		 SELECT `+orgColumns+` FROM org JOIN wallet w ON w.org_id = org.id`, []any{name, createdBy})
	if err != nil {
		return nil, orgWriteErr("create organization", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("create organization: %w", err)
		}
		return nil, fmt.Errorf("create organization: no row returned")
	}
	org, err := scanOrganization(rows)
	if err != nil {
		return nil, fmt.Errorf("create organization: %w", err)
	}
	return org, nil
}

// PatchOrganization 改名/改状态（nil = 不改；两者皆 nil 由 service 短路，不进
// 本方法）。改状态就是 kill switch：`status='disabled'` 让该组织的授予与倍率
// 权益整体失效（装载器把 org_active 折进成员条目）。
func (r *OrgRepo) PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error) {
	sets := make([]string, 0, 3)
	args := make([]any, 0, 3)
	if name != nil {
		args = append(args, *name)
		sets = append(sets, fmt.Sprintf("name = $%d", len(args)))
	}
	if status != nil {
		args = append(args, string(*status))
		sets = append(sets, fmt.Sprintf("status = $%d", len(args)))
	}
	if len(sets) == 0 {
		return r.GetOrganization(ctx, id)
	}
	sets = append(sets, "updated_at = now()")
	args = append(args, id)
	rows, err := r.query(ctx,
		`UPDATE public.organizations o SET `+strings.Join(sets, ", ")+
			fmt.Sprintf(" WHERE o.id = $%d", len(args))+
			` RETURNING `+orgColumns, args)
	if err != nil {
		return nil, orgWriteErr("patch organization", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("patch organization: %w", err)
		}
		return nil, fmt.Errorf("%w: organization id=%d", ErrNotFound, id)
	}
	org, err := scanOrganization(rows)
	if err != nil {
		return nil, fmt.Errorf("patch organization: %w", err)
	}
	return org, nil
}

// --- 替换写（TxStore 面：调用方事务） ---

// ReplaceOrgMembers 成员替换式写入（tx 版，不自开事务）：列表 = 目标成员集合
// （未列出即移除、空列表 = 清空），ownerUserID 必在列表内且是唯一 owner。
//
// **第一条语句是组织行锁**（lockOrganization）：替换写会 UPDATE 多行 org_members；
// 两个会话即使目标成员集合**不同**，只要组织相同、行集有交叠，逐行加锁的先后仍可能
// 成环（R4 实测：不同集合并发替换 238/300 次 40P01）。先锁 organizations 行 ⇒ 同一
// 组织的替换整体串行（锁序 organizations → org_members → users：K7′ 全序
// `org_wallets → organizations(FOR KEY SHARE) → org_members → users` 的子序列；本路径
// 不动 org_wallets、故无钱包锚，权威序见 spec 2026-12-12-org-shared-balance §3 K7′），
// 不同组织互不阻塞。这不是重试补丁，是把锁序变成结构性事实；重试只作兜底。
//
// 三步顺序是**必须**的，不是风格：
//  1. 不在列表的 active 行 → status='removed'（软移除：行保留，重新入组可再激活
//     ——`org_members_active_user` 是部分唯一索引，removed 行不占名额）；
//  2. 其余 active owner 先降为 member —— 否则第 3 步把新 owner 写成 active owner
//     会撞 `org_members_one_owner`（一个组织同时只有一个 active owner）；
//  3. 逐条 upsert 目标行（role 由是否等于 ownerUserID 决定，created_at 保留）。
//
// 「用户同时在两个组织里 active」由 `org_members_active_user` 结构性拒绝（23505）
// ——service 把它映射成 409，而不是在 Go 侧再做一次判据（那会与索引分叉）。
func (r *OrgRepo) ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error) {
	if err := r.lockOrganization(ctx, orgID); err != nil {
		return nil, err
	}
	cur, err := r.ListOrgMembers(ctx, orgID)
	if err != nil {
		return nil, err
	}
	want := make(map[int64]struct{}, len(userIDs))
	for _, uid := range userIDs {
		want[uid] = struct{}{}
	}
	for _, m := range cur {
		if m.Status != domain.OrgMembershipStatusActive {
			continue
		}
		if _, keep := want[m.UserID]; keep {
			continue
		}
		if err := r.exec(ctx,
			`UPDATE public.org_members SET status = 'removed', updated_at = now()
			 WHERE org_id = $1 AND user_id = $2`, []any{orgID, m.UserID},
			"remove organization member"); err != nil {
			return nil, err
		}
	}
	for _, m := range cur {
		if m.Role != domain.OrgRoleOwner || m.UserID == ownerUserID {
			continue
		}
		if m.Status != domain.OrgMembershipStatusActive {
			continue
		}
		if err := r.exec(ctx,
			`UPDATE public.org_members SET role = 'member', updated_at = now()
			 WHERE org_id = $1 AND user_id = $2`, []any{orgID, m.UserID},
			"demote organization owner"); err != nil {
			return nil, err
		}
	}
	for _, uid := range userIDs {
		role := domain.OrgRoleMember
		if uid == ownerUserID {
			role = domain.OrgRoleOwner
		}
		if err := r.exec(ctx,
			`INSERT INTO public.org_members (org_id, user_id, role, status) VALUES ($1, $2, $3, 'active')
			 ON CONFLICT (org_id, user_id) DO UPDATE
			 SET role = EXCLUDED.role, status = 'active', updated_at = now()`,
			[]any{orgID, uid, string(role)}, "upsert organization member"); err != nil {
			return nil, err
		}
	}
	return r.ListOrgMembers(ctx, orgID)
}

// ReplaceOrgGroupAssignments 组织级分组授予替换式写入（tx 版，不自开事务）：
// 列表 = 目标授予集合（未列出即撤销、空列表 = 清空），price_multiplier nil =
// 授予但不改价格（回退组默认）、0 = 该组对组织成员免费。
//
// **撤销差集读 ListOrgGroupAssignments（活组行集），所以软删组的存量行使永远
// 不在差集里、也就永不被本方法删除**——历史授予行原地保留（P3 对账/审计）。
// 撤销一个软删组不可能（写面不接受它）；要清理历史行必须走迁移/运维，不能靠
// 保存一次编辑器。
//
// 与成员替换同一条纪律：**第一条语句锁组织行**，不同授予集合并发的逐行 DELETE/
// INSERT 因此不会成环（锁序 organizations → org_group_assignments）。
func (r *OrgRepo) ReplaceOrgGroupAssignments(ctx context.Context, orgID int64, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error) {
	if err := r.lockOrganization(ctx, orgID); err != nil {
		return nil, err
	}
	cur, err := r.ListOrgGroupAssignments(ctx, orgID)
	if err != nil {
		return nil, err
	}
	want := make(map[int64]struct{}, len(assigns))
	for _, a := range assigns {
		want[a.GroupID] = struct{}{}
	}
	for _, a := range cur {
		if _, keep := want[a.GroupID]; keep {
			continue
		}
		if err := r.exec(ctx,
			`DELETE FROM public.org_group_assignments WHERE org_id = $1 AND group_id = $2`,
			[]any{orgID, a.GroupID}, "revoke organization group assignment"); err != nil {
			return nil, err
		}
	}
	for _, a := range assigns {
		var mult any
		if a.PriceMultiplier != nil {
			mult = int64(*a.PriceMultiplier)
		}
		if err := r.exec(ctx,
			`INSERT INTO public.org_group_assignments (org_id, group_id, price_multiplier) VALUES ($1, $2, $3)
			 ON CONFLICT (org_id, group_id) DO UPDATE
			 SET price_multiplier = EXCLUDED.price_multiplier, updated_at = now()`,
			[]any{orgID, a.GroupID, mult}, "upsert organization group assignment"); err != nil {
			return nil, err
		}
	}
	return r.ListOrgGroupAssignments(ctx, orgID)
}

// ListOrgGrantsForUser 用户经其 **active 组织**获得的全部分组授予（升序）。
//
// 这是「语义 A」的**唯一判据来源**（X6+X9）：可见性 = 行存在、价格 = 倍率非 nil，
// 两个消费面（repository 的组可见性 union 与展示面的倍率候选）都从这一份行集派生，
// 不再有第二条同形 SQL。判据一句话：
//   - `m.status='active' AND o.status='active'`：membership 与组织都要 active
//     ——kill switch 在 JOIN 谓词里生效，不在 Go 侧再判一次；
//   - `g.deleted_at IS NULL`：软删组不可见（同旧实现）；
//   - 不滤 `a.price_multiplier IS NULL`：授予但**不改价**也要可见。
//
// 展示路径查询数：旧实现「可见性 + 倍率候选」两条 SQL → 本方法一条（X9）。
func (r *OrgRepo) ListOrgGrantsForUser(ctx context.Context, userID int64) ([]*domain.OrgGrantedGroup, error) {
	rows, err := r.query(ctx,
		`SELECT a.group_id, a.price_multiplier
		 FROM public.org_members m
		 JOIN public.organizations o ON o.id = m.org_id
		 JOIN public.org_group_assignments a ON a.org_id = m.org_id
		 JOIN public."groups" g ON g.id = a.group_id
		 WHERE m.user_id = $1 AND m.status = 'active' AND o.status = 'active' AND g.deleted_at IS NULL
		 ORDER BY a.group_id`, []any{userID})
	if err != nil {
		return nil, fmt.Errorf("list org grants: %w", err)
	}
	defer rows.Close()
	out := make([]*domain.OrgGrantedGroup, 0, 8)
	for rows.Next() {
		var (
			grant domain.OrgGrantedGroup
			mult  sql.NullInt64
		)
		if err := rows.Scan(&grant.GroupID, &mult); err != nil {
			return nil, fmt.Errorf("list org grants: %w", err)
		}
		grant.PriceMultiplier = nullInt64IntPtr(mult)
		out = append(out, &grant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list org grants: %w", err)
	}
	return out, nil
}

// --- 装载器（billing 政策域数据源） ---
// LoadOrgPolicy 政策域成员快照（user_id → 成员身份切片）。SQL 形状冻结
// （spec §10）：**内连接合法**——成员行必然有组织行，且 `org_active` 必须在装载期
// 折进值里（kill switch 与倍率权益同源，不允许资金域再给第二份）。
// 只装 active 成员（removed 行不算成员）。
//
// **返回值是切片**（V1 长度 ≤1）：多组织放开只需删 `org_members_active_user`
// 部分唯一索引，政策域形状与热路径都不用重开（O5/O3）。`ORDER BY user_id, org_id`
// 让同一用户的成员顺序确定（切片后写顺序 = 装载顺序，不是 map 迭代序）。
func (r *OrgRepo) LoadOrgPolicy(ctx context.Context) (map[int64][]domain.OrgMembership, error) {
	rows, err := r.query(ctx,
		`SELECT m.user_id, m.org_id, (o.status = 'active') AS org_active
		 FROM public.org_members m
		 JOIN public.organizations o ON o.id = m.org_id
		 WHERE m.status = 'active'
		 ORDER BY m.user_id, m.org_id`, nil)
	if err != nil {
		return nil, fmt.Errorf("load org policy: %w", err)
	}
	defer rows.Close()
	out := make(map[int64][]domain.OrgMembership, 64)
	for rows.Next() {
		var (
			userID int64
			ms     domain.OrgMembership
		)
		if err := rows.Scan(&userID, &ms.OrgID, &ms.OrgActive); err != nil {
			return nil, fmt.Errorf("load org policy: %w", err)
		}
		out[userID] = append(out[userID], ms)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load org policy: %w", err)
	}
	return out, nil
}

// LoadOrgGroupMultipliers 组织级分组专属倍率行（org_id, group_id → 万分数）。
// SQL 形状冻结（spec §10）：读全表，`price_multiplier IS NULL` 的行（授予但不改
// 价格）在这里被丢弃 —— 缺失即「未设置」，查表落空后回退组默认。
//
// **ORDER BY org_id, group_id 是确定性来源**（X8+X17）：billing 把授予折进成员值
// 时按 org 分桶，同一切片的顺序就是这里的行序——没有它，多组织/多授予下快照内容
// 随数据库返回顺序漂移。返回切片而不是 map：顺序是契约的一部分。
func (r *OrgRepo) LoadOrgGroupMultipliers(ctx context.Context) ([]domain.OrgGroupGrant, error) {
	rows, err := r.query(ctx,
		`SELECT org_id, group_id, price_multiplier
		 FROM public.org_group_assignments
		 ORDER BY org_id, group_id`, nil)
	if err != nil {
		return nil, fmt.Errorf("load org group multipliers: %w", err)
	}
	defer rows.Close()
	out := make([]domain.OrgGroupGrant, 0, 64)
	for rows.Next() {
		var (
			g    domain.OrgGroupGrant
			mult sql.NullInt64
		)
		if err := rows.Scan(&g.OrgID, &g.GroupID, &mult); err != nil {
			return nil, fmt.Errorf("load org group multipliers: %w", err)
		}
		if !mult.Valid {
			continue
		}
		g.Mult = int(mult.Int64)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load org group multipliers: %w", err)
	}
	return out, nil
}

// lockOrganization 替换事务的**第一条语句**：锁组织行（K7′ 全序的 organizations 锚；
// 成员替换事务不动 org_wallets ⇒ 局部序 organizations → org_members → users 是 K7′
// 全序的子序列，权威序 = spec 2026-12-12-org-shared-balance §3 K7′）。
// 缺失 ⇒ ErrNotFound（service 之前已有 404 前置读，这里是事务内的一致性兜底）。
// 组织只有软状态 disabled、没有硬删，所以「行不存在」只可能是接线错误。
func (r *OrgRepo) lockOrganization(ctx context.Context, orgID int64) error {
	rows, err := r.query(ctx,
		`SELECT id FROM public.organizations WHERE id = $1 FOR UPDATE`, []any{orgID})
	if err != nil {
		return fmt.Errorf("lock organization: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return fmt.Errorf("lock organization: %w", err)
		}
		return fmt.Errorf("%w: organization id=%d", ErrNotFound, orgID)
	}
	return nil
}

// scanOrganization 按 orgColumns 列序读一行。
func scanOrganization(rows rowScanner) (*domain.Organization, error) {
	var (
		org domain.Organization
		err error
	)
	if err = rows.Scan(&org.ID, &org.Name, &org.Status, &org.CreatedBy, &org.CreatedAt, &org.UpdatedAt); err != nil {
		return nil, err
	}
	return &org, nil
}

// query 执行读语句（ent 驱动载体，ENTSql Rows）。
func (r *OrgRepo) query(ctx context.Context, query string, args []any) (*entsql.Rows, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// exec 执行一条写语句（不关心行数）。
func (r *OrgRepo) exec(ctx context.Context, query string, args []any, what string) error {
	exe := &entSettleTx{drv: r.driver}
	if _, err := exe.ExecAffected(ctx, query, args); err != nil {
		return orgWriteErr(what, err)
	}
	return nil
}

// orgWriteErr 把组织写面的 PG 约束违反归一成 ErrConflict（spec §9.1「冲突 = 409」）：
// 沿 raw SQL 直穿会让 service 的 mapRepoErr 认不出来、handler 落 500。
//
//   - 23505：两个部分唯一索引（`org_members_active_user` = 用户已在另一个组织里
//     active；`org_members_one_owner` = 组织已有 active owner）与并发替换撞索引；
//   - 23503：外键（请求体引用的 user/group 在 service 校验后消失的竞态，或
//     `created_by` 接线错误）。对客户端同样是「与当前持久状态冲突」而不是内部错误。
//
// 判定复用同包的 isUniqueViolation（先例 supplier_business_repo.go），不另造一份。
func orgWriteErr(what string, err error) error {
	if isUniqueViolation(err) || isForeignKeyViolation(err) {
		return fmt.Errorf("%w: %s", ErrConflict, what)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// isForeignKeyViolation 判 PG 外键违反（23503）。
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

// --- Repository 门面转发（org-admin-completeness 新增的方法面） ---
//
// 落点说明（spec §5）：**已有**门面在 repository.go（`ListOrganizations` /
// `CreateOrganization` 等），本次新增的两个方法按 `org_owner_repo.go:659` 的先例
// 放在本文件 —— repository.go 不在本单的允许路径里，且把新方法塞进去会让那条
// 「门面集中一处」的既有约定与本单的路径白名单互相矛盾。

func (r *Repository) ListOrganizationsPage(ctx context.Context, search string, status *domain.OrgStatus, limit, offset int) ([]*domain.Organization, int64, error) {
	return r.Orgs.ListOrganizationsPage(ctx, search, status, limit, offset)
}

func (r *Repository) CreateOrganizationForOwner(ctx context.Context, name string, ownerUserID int64) (*domain.Organization, error) {
	return r.Orgs.CreateOrganizationForOwner(ctx, name, ownerUserID)
}
