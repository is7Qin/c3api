// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqlgraph"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/account"
	"github.com/is7qin/c3api/internal/ent/tempbalance"
	"github.com/is7qin/c3api/internal/ent/user"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// UserRepo 用户（顶层实体）持久化。
type UserRepo struct {
	client *ent.Client
	// driver 为 raw SQL（原子资源方法）用：普通 client 与 tx client（WithTx 内）
	// 均可用。ent v0.14 生成代码无 ExecContext/QueryContext，
	// raw SQL 经 dialect.Driver 统一执行。
	driver dialect.Driver
}

// UpdateUserBalance 原子增减余额：SET balance = balance + delta——
// 服务端原子，不读改写（并发增量不丢）；普通 client 与 tx client 均可用。
// 用户不存在 → ErrNotFound（0 行受影响 = 用户已删除，兑换编排整体回滚）。
func (r *UserRepo) UpdateUserBalance(ctx context.Context, userID, delta int64) error {
	u := sql.Update(user.Table).
		Set(user.FieldBalance, sql.ExprFunc(func(b *sql.Builder) {
			b.Ident(user.FieldBalance).WriteString(" + ").Arg(delta)
		})).
		Where(sql.EQ(user.FieldID, userID))
	n, err := execUpdate(ctx, r.driver, u)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, userID)
	}
	return nil
}

// UpdateUserMaxConcurrency 原子更新并发上限：0 = 不限语义特判入 SQL
// 单语句（CASE WHEN max_concurrency = 0 THEN value ELSE max_concurrency + value
// END）——当前不限直接设为 value，非 0 累加，无读改写竞态。
// 用户不存在 → ErrNotFound。
func (r *UserRepo) UpdateUserMaxConcurrency(ctx context.Context, userID int64, value int) error {
	u := sql.Update(user.Table).
		Set(user.FieldMaxConcurrency, sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("CASE WHEN ").
				Ident(user.FieldMaxConcurrency).WriteString(" = 0 THEN ")
			b.Arg(value)
			b.WriteString(" ELSE ").
				Ident(user.FieldMaxConcurrency).WriteString(" + ")
			b.Arg(value)
			b.WriteString(" END")
		})).
		Where(sql.EQ(user.FieldID, userID))
	n, err := execUpdate(ctx, r.driver, u)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, userID)
	}
	return nil
}

// ListUserEmails 批量取邮箱（/api/admin/users-top TopN 回填；id IN 一次查询——
// 防逐 id N+1）。缺失 id 不在 map（调用方按需兜底空串）；空 ids → nil map。
func (r *UserRepo) ListUserEmails(ctx context.Context, ids []int64) (map[int64]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := r.client.User.Query().
		Where(user.IDIn(ids...)).
		Select(user.FieldID, user.FieldEmail).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(rows))
	for _, u := range rows {
		out[u.ID] = u.Email
	}
	return out, nil
}

// UsersByNormalizedEmail 折叠邮箱匹配（`lower(btrim(email)) = $1`）的全部账号 id，
// 升序。**邀请面的唯一账号匹配判据**（spec §4.5/§9.3 的 `email_normalized =
// lower(trim(email))`）：`users.email` 的唯一键是**大小写敏感**的（0001 baseline），
// 所以同一个 normalized 值可能对应多个大小写变体账号——accept 必须据此在事务内
// 校验「登录邮箱 == email_normalized」，并对多账号歧义 fail-closed（不得任选其一）。
//
// 调用方是 `repository.TxStore`（accept 的事务内读，与 FOR UPDATE 的邀请行同一连接）；
// 池面同样可用，但邀请写路径只许在事务闭包里读（见 service.org_invite_tx_gate_test）。
func (r *UserRepo) UsersByNormalizedEmail(ctx context.Context, emailNormalized string) ([]int64, error) {
	rows := &sql.Rows{}
	if err := r.driver.Query(ctx,
		`SELECT id FROM public.users WHERE lower(btrim(email)) = $1 ORDER BY id`,
		[]any{emailNormalized}, rows); err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]int64, 0, 2)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CreateTempBalance 创建临时额度行（注册赠品、兑换码兑换等）：每笔独立行、
// 独立到期（多笔不同到期共存 FEFO 扣费）。user_id 外键必存在
// （服务层先 CreateUser 拿到 id）。expiresAt/note 为 nil 时不落该列（nil = 永久）；
// 兑换码路径必非零（temp_balance 码 resource_expires_at 生成时必填，决策 4）。
// WithTx 事务内经 tx client 插入，随整体提交/回滚；普通 client 亦可用。
func (r *UserRepo) CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error {
	_, err := r.client.TempBalance.Create().
		SetUserID(userID).
		SetAmount(amount).
		SetNillableExpiresAt(expiresAt).
		SetNillableNote(note).
		Save(ctx)
	return err
}

// ListUserTempBalances 用户侧有效临时额度（/api/user/temp-balances）：amount > 0
// AND (expires_at IS NULL OR expires_at > now) ORDER BY expires_at ASC——PG
// ASC 默认 NULLS LAST（永久最后），与 billing_settle_sql.go FEFO 车道 temp_pool
// 窗口序语义逐条件一致（同源排序：扣费顺序 = 展示顺序，用户可见"哪个先过期"）。
func (r *UserRepo) ListUserTempBalances(ctx context.Context, userID int64) ([]*domain.TempBalance, error) {
	rows, err := r.client.TempBalance.Query().
		Where(tempbalance.And(
			tempbalance.UserIDEQ(userID),
			tempbalance.AmountGT(0),
			tempbalance.Or(tempbalance.ExpiresAtIsNil(), tempbalance.ExpiresAtGT(time.Now())),
		)).
		Order(tempbalance.ByExpiresAt()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.TempBalance, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTempBalance(row))
	}
	return out, nil
}

// ListTempBalances 管理侧临时额度全量列表（/api/admin/temp-balances）：无有效过滤
// （含过期/用尽/负扣减行——管理需要历史与状态全量视角，与用户侧"仅有效额度"
// 分明）；userID > 0 时按用户筛选（0 = 全部）；sort 白名单（expires_at/
// amount/created_at，非法 → ErrInvalidSort）+ order；分页 total 与行集同条件。
func (r *UserRepo) ListTempBalances(ctx context.Context, q ListQuery, userID int64) ([]*domain.TempBalance, int64, error) {
	pred := r.client.TempBalance.Query()
	if userID > 0 {
		pred = pred.Where(tempbalance.UserIDEQ(userID))
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	order, err := sortOrder(q, tempBalanceSortFields)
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
	out := make([]*domain.TempBalance, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainTempBalance(row))
	}
	return out, int64(total), nil
}

// toDomainTempBalance ent 行 → 领域对象（只读查询面）。
func toDomainTempBalance(row *ent.TempBalance) *domain.TempBalance {
	return &domain.TempBalance{
		ID:        row.ID,
		UserID:    row.UserID,
		Amount:    row.Amount,
		ExpiresAt: row.ExpiresAt,
		Note:      row.Note,
		CreatedAt: row.CreatedAt,
	}
}

func (r *UserRepo) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	row, err := r.client.User.Create().
		SetEmail(u.Email).
		SetPasswordHash(u.PasswordHash).
		SetRole(user.Role(u.Role)).
		SetStatus(user.Status(u.Status)).
		SetMaxConcurrency(u.MaxConcurrency).
		SetBalance(u.Balance).
		SetBalanceWarningThreshold(u.BalanceWarningThreshold).
		Save(ctx)
	if err != nil {
		// email 唯一冲突（并发注册双过 pre-check → 一者撞 23505）→ ErrConflict
		// （service 映射 409；不映射 → 裸 PG 错误 → 500）。
		if sqlgraph.IsUniqueConstraintError(err) {
			return nil, fmt.Errorf("%w: email=%q", ErrConflict, u.Email)
		}
		return nil, err
	}
	return toDomainUser(row), nil
}

// GetUser 按 id 取用户；缺失 → ErrNotFound。
func (r *UserRepo) GetUser(ctx context.Context, id int64) (*domain.User, error) {
	row, err := r.client.User.Get(ctx, id)
	if err != nil {
		return nil, errMissingID(err, id)
	}
	return toDomainUser(row), nil
}

// CountUsers 用户总数（注册 bootstrap 用：表空 = 首个注册 = platform_admin，
// 见 service.RegisterUser）。
func (r *UserRepo) CountUsers(ctx context.Context) (int64, error) {
	n, err := r.client.User.Query().Count(ctx)
	return int64(n), err
}

// GetUserByEmail 按邮箱取用户；未找到返回 (nil, nil)（登录/注册查重用）。
func (r *UserRepo) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	row, err := r.client.User.Query().Where(user.EmailEQ(email)).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainUser(row), nil
}

func (r *UserRepo) ListUsers(ctx context.Context, q ListQuery) ([]*domain.User, int64, error) {
	pred := r.client.User.Query()
	if q.Email != "" {
		pred = pred.Where(user.EmailContainsFold(q.Email))
	}
	if q.SupplierSurface {
		roles := domain.SupplierSurfaceRoles() // 单一事实源，不得重抄角色名
		in := make([]user.Role, len(roles))
		for i, r := range roles {
			in[i] = user.Role(r)
		}
		pred = pred.Where(user.RoleIn(in...))
	} else if q.Role != "" {
		pred = pred.Where(user.RoleEQ(user.Role(q.Role)))
	}
	total, err := pred.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	order, err := sortOrder(q, userSortFields)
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
	out := make([]*domain.User, 0, len(rows))
	for _, row := range rows {
		out = append(out, toDomainUser(row))
	}
	return out, int64(total), nil
}

// UserPatch 用户更新补丁（管理面 PUT patch 语义）：显式字段 = 请求显式提供的
// 字段；role/status 无条件写（无增量写者）；balance/max_concurrency 显式设置
// 时必带旧值条件（OldXxx = GET 快照，服务层重试时重读刷新）——旧值不满足
// （期间有扣费/并发变更）→ 0 行 → ErrConflict，绝不无条件覆盖并发增量
// （v02 核实：GET 快照陈旧值写回与 flusher 扣费双向覆盖，余额凭空复活）。
//
// R1-c：canonical 在 internal/inputmodel；为何必须是别名（而非新定义）见 inputmodel_identity.go。
type UserPatch = inputmodel.UserPatch

// UpdateUser 按 patch 更新（email 不可变、密码走 UpdateUserPassword）。价格
// 倍率按组挂在 group_assignments 上，用户本体无倍率字段——见
// GroupAssignmentRepo.SetMultiplier。
// 条件更新形态 `Update().Where(id, balance=old)`（原子原语同族：不用
// FOR UPDATE 行锁——跨请求持锁与多实例不兼容）；0 行命中：用户缺失 →
// ErrNotFound，条件不满足（期间有扣费）→ ErrConflict（service 层重读重试
// ≤3 次，new 保持管理员显式意图）。成功路径 UPDATE + Get 返回行（与旧
// UpdateOneID 的 UPDATE + re-SELECT 同往返数）。
func (r *UserRepo) UpdateUser(ctx context.Context, p *UserPatch) (*domain.User, error) {
	if p.MaxConcurrency != nil && p.OldMaxConcurrency == nil {
		return nil, fmt.Errorf("repository: UpdateUser patch: max_concurrency set without old value")
	}
	if p.Balance != nil && p.OldBalance == nil {
		return nil, fmt.Errorf("repository: UpdateUser patch: balance set without old value")
	}
	upd := r.client.User.Update().Where(user.ID(p.ID))
	if p.Role != nil {
		upd.SetRole(user.Role(*p.Role))
	}
	if p.Status != nil {
		upd.SetStatus(user.Status(*p.Status))
	}
	if p.MaxConcurrency != nil {
		upd.Where(user.MaxConcurrency(*p.OldMaxConcurrency))
		upd.SetMaxConcurrency(*p.MaxConcurrency)
	}
	if p.Balance != nil {
		upd.Where(user.Balance(*p.OldBalance))
		upd.SetBalance(*p.Balance)
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, errMissingID(err, p.ID)
	}
	if n == 0 {
		// 0 行命中：用户缺失或条件不满足——回查区分（ErrNotFound / ErrConflict）。
		if _, err := r.client.User.Get(ctx, p.ID); err != nil {
			return nil, errMissingID(err, p.ID)
		}
		return nil, fmt.Errorf("%w: id=%d balance/max_concurrency changed concurrently", ErrConflict, p.ID)
	}
	row, err := r.client.User.Get(ctx, p.ID)
	if err != nil {
		return nil, errMissingID(err, p.ID)
	}
	// 供应商生命周期：**禁用**（status != active）⇒ 同事务连带禁用其名下账号
	// （spec 2026-10-09 §2.7-1）。用户行 UPDATE 已在本事务内对其加行锁；账号写面的
	// 归属校验（ownership.go）以 FOR UPDATE 锁同一 users 行 ⇒ 两条路径串行化
	// （消灭「先读 active ⇒ 禁用提交 ⇒ 再写归属」的 TOCTOU）。账号快照由调度器
	// 周期同步（≤ SyncInterval）收敛（见报告偏离说明）。
	if p.Status != nil && *p.Status != domain.UserStatusActive {
		if _, err := r.client.Account.Update().
			Where(account.SupplierUserID(p.ID)).
			Where(account.EnabledEQ(true)).
			SetEnabled(false).
			Save(ctx); err != nil {
			return nil, err
		}
	}
	return toDomainUser(row), nil
}

// UpdateUserPassword 单语句原子改密 + JWT 撤销（spec 2026-08-25-jwt-password-
// revocation）：SET password_hash=$new, token_version=token_version+1——服务端
// 原子递增，不读改写（并发双改密版本号不回退；UpdateUserBalance 同款原子原语）。
// 递增即撤销该用户全部既有 JWT（RequireJWT/adminAuth 快照比对 Claims.Ver）。
func (r *UserRepo) UpdateUserPassword(ctx context.Context, id int64, passwordHash string) error {
	u := sql.Update(user.Table).
		Set(user.FieldPasswordHash, passwordHash).
		Set(user.FieldTokenVersion, sql.ExprFunc(func(b *sql.Builder) {
			b.Ident(user.FieldTokenVersion).WriteString(" + ").Arg(1)
		})).
		Where(sql.EQ(user.FieldID, id))
	n, err := execUpdate(ctx, r.driver, u)
	if err != nil {
		return errMissingID(err, id)
	}
	if n == 0 {
		return fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	return nil
}

// UpdateUserBalanceWarningThreshold 设置余额预警阈值（0 = 关闭），并返回本次
// 写入前的阈值。PostgreSQL 18 old/new RETURNING 将旧值捕获与 LWW 写入合为
// 单语句；并发写者各自拿到紧邻本次写入的前值。用户缺失 → ErrNotFound。
func (r *UserRepo) UpdateUserBalanceWarningThreshold(ctx context.Context, userID int64, threshold int64) (*domain.User, int64, error) {
	const q = `UPDATE "users" SET "balance_warning_threshold" = $1, "updated_at" = now() WHERE "id" = $2 RETURNING old."balance_warning_threshold", new."id", new."email", new."password_hash", new."role", new."status", new."max_concurrency", new."balance", new."balance_warning_threshold", new."token_version", new."created_at", new."updated_at"`
	rows := &sql.Rows{}
	if err := r.driver.Query(ctx, q, []any{threshold, userID}, rows); err != nil {
		return nil, 0, fmt.Errorf("update user balance warning threshold: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, 0, fmt.Errorf("update user balance warning threshold: %w", err)
		}
		return nil, 0, fmt.Errorf("%w: id=%d missing", ErrNotFound, userID)
	}
	updated := &domain.User{}
	var previousThreshold int64
	var role, status string
	if err := rows.Scan(
		&previousThreshold,
		&updated.ID,
		&updated.Email,
		&updated.PasswordHash,
		&role,
		&status,
		&updated.MaxConcurrency,
		&updated.Balance,
		&updated.BalanceWarningThreshold,
		&updated.TokenVersion,
		&updated.CreatedAt,
		&updated.UpdatedAt,
	); err != nil {
		return nil, 0, fmt.Errorf("scan updated user balance warning threshold: %w", err)
	}
	updated.Role = domain.Role(role)
	updated.Status = domain.UserStatus(status)
	return updated, previousThreshold, nil
}

// LoadUsers 全量用户快照（Auth 内存表：RequireJWT 用户状态校验 + token_version
// 撤销比对 + adminAuth 快照 role 覆盖 claims（降权即时生效）；用户变更走
// invalidate → Reload 全量刷新，不用 DB 直查）。一次查询带 status+role+
// token_version 三列（快照条目单次查找零分配；spec 2026-08-25-jwt-password-
// revocation）。
func (r *UserRepo) LoadUsers(ctx context.Context) (map[int64]domain.UserSnapshot, error) {
	rows, err := r.client.User.Query().Select(user.FieldID, user.FieldStatus, user.FieldRole, user.FieldTokenVersion).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]domain.UserSnapshot, len(rows))
	for _, row := range rows {
		out[row.ID] = domain.UserSnapshot{Status: domain.UserStatus(row.Status), Role: domain.Role(row.Role), TokenVersion: row.TokenVersion}
	}
	return out, nil
}

// Wallet 钱包快照条目（两分量；单位）——与 `billing.Wallet` 是**同一类型**：两边
// 都是 `struct{ Balance, Credit int64 }` 的别名。不是 import 别名，因为本包的生产
// 代码不得 import `internal/billing`（architecture importgraph 的 allow 矩阵 + 本包
// 测试要装配 billing 会成环）；同一性由 `billing.BalanceLoader` 的装配点编译期钉住
// （字段名/类型改一个字符，cmd/server 注入即编译失败）。
type Wallet = struct {
	Balance int64
	Credit  int64
}

// LoadWallets 全量钱包快照（id → {Balance, Credit} 单位；计费"可花"判据的数据源，
// billing.Balances.Reload 调用）。**一条 SQL** 同时装载两个分量：users.balance +
// temp_balances 里未过期正额合计（spec wallet-spendable §4 冻结形状）。
//
// 谓词 `amount > 0 AND (expires_at IS NULL OR expires_at > now())` 与
// billing_settle_sql.go 的余额车道（`NOT IN` 子查询）与 FEFO 车道（`IN` 子查询 /
// `temp_pool`）**逐字同形**——请求期的"有没有钱"与结算期的"从哪扣"必须认同一批
// 行，否则会出现「预检说有钱、结算说不算授信」的静默错判。
//
// 形状要点：
//   - **LEFT JOIN**（不是内连接）+ `COALESCE(c.credit, 0)`：无授信用户（或只有
//     过期/负额行的用户）必须照常出行且 credit=0——内连接会把它们整行滤掉 ⇒
//     快照缺失 ⇒ 预检 402（把没授信的人误判成"不存在"）；
//   - `SUM(bigint)` 返回 numeric ⇒ 显式 `::bigint`（同 billing_settle_sql.go 的
//     `SUM(cost)::numeric` 那一侧的单位纪律）；
//   - `amount` 可负（扣减记录），但谓词带 `amount > 0` ⇒ 负行两侧都忽略，credit
//     恒 ≥ 0（不变量）。
//
// 装载失败必须返回 error（调用方 fail-safe 保留旧快照）：授信分量失败**不得**半
// 装载成 credit=0——那会把有授信用户在下一个结算窗口前全部打成 402。用户专属
// 倍率按组挂在 group_assignments 上，不在此查询（见 GroupRepo.LoadAssignmentMultipliers）。
func (r *UserRepo) LoadWallets(ctx context.Context) (map[int64]Wallet, error) {
	const q = `SELECT u.id, u.balance, COALESCE(c.credit, 0)::bigint
FROM users u
LEFT JOIN (
	SELECT user_id, SUM(amount) AS credit
	FROM temp_balances
	WHERE amount > 0 AND (expires_at IS NULL OR expires_at > now())
	GROUP BY user_id) c ON c.user_id = u.id`
	rows := &sql.Rows{}
	if err := r.driver.Query(ctx, q, []any{}, rows); err != nil {
		return nil, fmt.Errorf("load wallets: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]Wallet, 64)
	for rows.Next() {
		var uid int64
		var w Wallet
		if err := rows.Scan(&uid, &w.Balance, &w.Credit); err != nil {
			return nil, fmt.Errorf("load wallets: %w", err)
		}
		out[uid] = w
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load wallets: %w", err)
	}
	return out, nil
}
