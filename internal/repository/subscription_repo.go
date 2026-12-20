// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// subscription_repo.go 是订阅制四张表（`subscription_plans` / `subscriptions` /
// `subscription_cycles` / `subscription_events`）的持久面（任务 spec
// `subscription-service` §4.2；设计 `subscription-plans` v13 §6.1/§7.3）。
//
// # 为什么是 raw SQL，且**没有**子仓库结构体
//
// 四张表由手写迁移 `0023_subscription_core` 建（无 ent schema —— 新增 ent 表会重写
// 冻结的 `0001_baseline`，见该迁移文件头），因此没有 ent client 可用，只能走
// `r.driver`（`dialect.Driver`）。
//
// 本文件的方法**直接挂在 `*Repository` 上**，而不是像 `OrgRepo`/`ProbeRuleRepo`
// 那样拆一个子结构体：这些表没有常驻状态（不需要 `client`、不需要 `pool`），
// 子结构体只会是一个只含 `driver` 字段的空壳 + 三十多个纯转发方法。而
// `WithTx` 注入的 tx 版 `*Repository` 的 `r.driver` 就是 `txDriver` ⇒ 直接挂在
// `*Repository` 上就同时得到「常驻连通面」与「事务面」两种载体，
// `repository.TxStore` 也由同一个接收者满足（无需门面转发）。
//
// # 锁序（spec §4.2 / 设计 §7.3，**冻结**）
//
// 事务内固定 `subscription_cycles → temp_balances → users → subscriptions`。
// 因此本文件里：
//   - 周期行的行锁原语叫 `GetCycleForUpdate` / `GetOpenCycleForUpdate`（`FOR UPDATE`）；
//   - 授信行锁原语叫 `LockTempBalanceAmount`（`SELECT amount … FOR UPDATE`）；
//   - 余额条件扣叫 `DebitUserBalanceIfEnough`；
//   - `subscriptions` 的写（`UpdateSubscriptionActivation/Status/Terms`、
//     `SetAutoRenew`、`SetCanceledAt`）**永不**反向回头再锁 cycles/temp/users ——
//     违反这条的唯一后果是 40P01（`pgretry.IsRetryableTxErr` 兜底重试，但那是补救
//     不是设计）。
//
// # 时间戳
//
// 审计/时间戳列（`created_at`、`updated_at`、`settled_at`、`paid_at`、事件
// `created_at`）一律用 SQL `now()`（spec §1 的 closeCycle 伪码就是这样写的）。
// **业务判据**（周期折算 bp、边界比较、过期判定）一律用 service 传入的 `now`——
// "repo 不取 now" 指的是后者。
//
// # NULL 与 0 的区别
//
// `group_id` / `grant_temp_balance_id` / `order_id` / `canceled_at` / `settled_at`
// / `close_reason` 的 NULL 都有语义（"不授予"/"0 额周期无授信行"/"非付款触发"/
// "未终态"/"未收口"），扫描一律用指针，禁止折成 0。

import (
	"context"
	"errors"
	"fmt"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// 列清单（SELECT 与 RETURNING 共用）：加列/改序只许改这里，scan 函数与之逐列对应。
const (
	subscriptionPlanColumns = `id, name, description, period_kind, period_count, price,
		allowance, renew_at_current_price, group_id, concurrency_floor, grace_days,
		enabled, sort, deleted_at, created_at, updated_at`

	subscriptionColumns = `id, user_id, plan_id, period_kind, period_count, price, allowance,
		group_id, concurrency_floor, grace_days, status, source, started_at, period_start,
		period_end, anchor_day, auto_renew, canceled_at, created_at, updated_at`

	subscriptionCycleColumns = `id, subscription_id, cycle_index, segment, plan_id,
		period_kind, period_count, price, allowance, group_id, concurrency_floor, grace_days,
		period_start, period_end, granted_amount, proration_bp, charged_amount,
		credit_discount, change_kind, unused_amount, grant_temp_balance_id, order_id,
		issued_at, settled_at, close_reason`

	subscriptionEventColumns = `id, subscription_id, cycle_index, action, actor_kind,
		actor_id, detail, created_at`
)

// 与管理面 page_size 上限一致，否则按请求页宽计算的 offset 会跳行。
const subscriptionListLimitMax = 1000

// clampListWindow 套餐和订阅列表共用（Limit<=0 → 20，Offset<0 → 0）。
// 用户面各自更小的上限由 handler 校验。
func clampListWindow(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 20
	}
	if limit > subscriptionListLimitMax {
		limit = subscriptionListLimitMax
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// SubscriptionDetailReader 只暴露管理详情和个人列表装配需要的读面，不借用写事务的锁定原语。
type SubscriptionDetailReader interface {
	ListSubscriptions(ctx context.Context, q inputmodel.SubscriptionListQuery) ([]*domain.Subscription, int64, error)
	ListCyclesBySubscriptionIDs(ctx context.Context, subIDs []int64) (map[int64][]*domain.SubscriptionCycle, error)
	GetUserTempBalancesByIDs(ctx context.Context, userID int64, ids []int64) (map[int64]*domain.TempBalance, error)
	GetSubscription(ctx context.Context, id int64) (*domain.Subscription, error)
	GetPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error)
	ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error)
	ListCyclePages(ctx context.Context, subIDs []int64, limit, offset int) (map[int64]domain.SubscriptionCyclePage, error)
	GetOpenCycle(ctx context.Context, subID int64) (*domain.SubscriptionCycle, error)
	ListEventsPage(ctx context.Context, subID int64, limit, offset int) ([]*domain.SubscriptionEvent, int64, error)
	GetTempBalance(ctx context.Context, id int64) (*domain.TempBalance, error)
}

// WithSubscriptionSnapshot 固定同一只读快照，避免升级在分页与授信查询间换段。
func (r *Repository) WithSubscriptionSnapshot(ctx context.Context, read func(SubscriptionDetailReader) error) error {
	if r.driver == nil {
		return errSubscriptionNoDriver
	}
	tx, err := r.driver.Tx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback() // nolint:errcheck // Commit 后忽略 ErrTxDone
	view := &Repository{driver: &txDriver{tx: tx, drv: r.driver}}
	if _, err := view.subExec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY`); err != nil {
		return err
	}
	if err := read(view); err != nil {
		return err
	}
	return tx.Commit()
}

// --- 底层语句载体 ---

// subQuery 执行读语句（ent 驱动载体；事务内 `r.driver` 即 txDriver）。
func (r *Repository) subQuery(ctx context.Context, query string, args ...any) (*entsql.Rows, error) {
	if r.driver == nil {
		return nil, errSubscriptionNoDriver
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// errSubscriptionNoDriver 装配缺失（裸 `&Repository{}` 的测试构造）。
var errSubscriptionNoDriver = errors.New("repository: subscription store requires a dialect driver")

// subExec 执行一条写语句并返回受影响行数。
func (r *Repository) subExec(ctx context.Context, query string, args ...any) (int64, error) {
	if r.driver == nil {
		return 0, errSubscriptionNoDriver
	}
	exe := &entSettleTx{drv: r.driver}
	return exe.ExecAffected(ctx, query, args)
}

// subscriptionWriteErr 把 PG 约束违反归一成 `ErrConflict`（service 的 409 判据）：
//
//   - 23505：`subscription_plans_name_key`（套餐重名）、`subscription_cycles_slot_key`
//     （同槽同段重复发放）、`subscription_cycles_order_id`（一单两周期）、
//     `subscriptions_one_active_user`（一人一活跃）；
//   - 23503：外键（plan/user/group 在 service 校验后消失的竞态）。
//
// 不归一化会让 service 认不出、handler 落 500（既有 `orgWriteErr` 同款判据）。
//
// 归一化后的**文案只有 curated 的 what**（见 `conflictError`），原始 PG 错误走
// `Unwrap() []error` 留在链上：23505 与 23503 都折成同一个 `ErrConflict`，调用方要
// 区分「可预期的唯一冲突」与「外键竞态」只能靠 SQLSTATE（`IsUniqueViolation`；0024
// 的 sweep 用它决定「Warn 并跳过」还是「计失败」，评审 B 的 L8）。丢链会把 SQLSTATE
// 在归一化那一步丢掉，service 再也分不出来。
func subscriptionWriteErr(what string, err error) error {
	if isUniqueViolation(err) || isForeignKeyViolation(err) {
		return &conflictError{what: what, cause: err}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// conflictError 是订阅写面对「与当前持久状态冲突」（409）的归一化错误：客户端文案
// 与错误链**分开**。
//
// 为什么不能直接 `fmt.Errorf("%w: %s: %w", ErrConflict, what, err)`：这个错误会一路
// 走到响应体——`httpface` 对 `ErrConflict` 直接 `WriteErr(w, 409, err.Error())`，
// service 的 `mapRepoErrCore` 只剥掉哨兵前缀。把 PG 主消息与**约束名**带进去
// （`duplicate key value violates unique constraint "orders_one_pending_segment"`）
// 等于把库内命名泄漏给客户端，且客户端拿它做不了任何事（评审 B2）。所以 `Error()`
// 只吐 curated 的 what —— 与 `org_repo.go` 的 `orgWriteErr` 同款口径。
//
// 原始 PG 错误仍以第二条 `Unwrap` 保留在链上：
//   - 日志可以打完整链（`%v` 之外的 detail）；
//   - `errors.As` 仍能取到 `*pgconn.PgError`，`IsUniqueViolation` 的 SQLSTATE 判据
//     在归一化后依然成立（0024 的 sweep 依赖它）。
//
// `ErrConflict` 同时挂在链上（第一条）⇒ `errors.Is(err, ErrConflict)` 仍是 409 判据，
// 且 service 的 `TrimPrefix(err.Error(), ErrConflict.Error()+": ")` 得到的正是 what。
type conflictError struct {
	what  string
	cause error
}

func (e *conflictError) Error() string { return ErrConflict.Error() + ": " + e.what }

// Unwrap 返回 `[]error{ErrConflict, cause}`：哨兵给出 409 分类，cause 给出 SQLSTATE
// /约束名等运维细节。刻意不用单值 Unwrap——单值只能保一个，另一个必然丢失。
func (e *conflictError) Unwrap() []error { return []error{ErrConflict, e.cause} }

// IsUniqueViolation 报告 err（含其错误链）是否来自 PostgreSQL 的 23505
// （`unique_violation`）。
//
// 为什么需要它：本包的写面把 23505（唯一冲突）与 23503（外键竞态）**都**归一成
// `ErrConflict`——对用户面两者都是 409，但后台任务里它们的处置完全不同。0024 的
// `orders_one_pending_subscription_per_user` / `orders_one_pending_segment` 让
// 「同槽/同用户已有另一张未决单」成为**可预期失败**（Warn 一次、本轮跳过）；
// 而外键违规意味着订阅/用户被并发删掉，是真实失败，必须计入 `Failures` 而不是被
// 标成 `pending_slot_conflict` 静默吞掉（评审 B 的 L8）。
//
// 判定沿用本包既有的 `isUniqueViolation`（`supplier_business_repo.go`：`errors.As`
// 到 `*pgconn.PgError` 后比 `Code == "23505"`），不另造一份 SQLSTATE 表。
func IsUniqueViolation(err error) bool {
	return isUniqueViolation(err)
}

// IsPendingSegmentConflict 只认同槽未决单唯一约束，排除订单号和用户级唯一冲突。
func IsPendingSegmentConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == "orders_one_pending_segment" && isUniqueViolation(pgErr)
}

// --- 套餐目录 ---

// scanSubscriptionPlan 按 subscriptionPlanColumns 的列序扫描一行。
func scanSubscriptionPlan(rows rowScanner) (*domain.SubscriptionPlan, error) {
	var p domain.SubscriptionPlan
	err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.PeriodKind, &p.PeriodCount,
		&p.Price, &p.Allowance, &p.RenewAtCurrentPrice, &p.GroupID, &p.ConcurrencyFloor,
		&p.GraceDays, &p.Enabled, &p.Sort, &p.DeletedAt, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListPlans 套餐列表 + 总数（total 与行集同条件——两份 WHERE 分叉会让 total 与列表
// 不一致而无人发现，故共用 planListWhere）。
func (r *Repository) ListPlans(ctx context.Context, q inputmodel.PlanListQuery) ([]*domain.SubscriptionPlan, int64, error) {
	where, args := planListWhere(q)
	var total int64
	rows, err := r.subQuery(ctx, `SELECT count(*) FROM public.subscription_plans p `+where, args...)
	if err != nil {
		return nil, 0, err
	}
	if !rows.Next() {
		err := rows.Err()
		rows.Close() // nolint:errcheck // 已判定无行，关闭错误不改变判决
		if err != nil {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("%w: plan count returned no row", domain.ErrInternal)
	}
	scanErr := rows.Scan(&total)
	closeErr := rows.Close()
	if scanErr != nil {
		return nil, 0, scanErr
	}
	if closeErr != nil {
		return nil, 0, closeErr
	}

	limit, offset := clampListWindow(q.Limit, q.Offset)
	listArgs := append(append([]any{}, args...), limit, offset)
	rows, err = r.subQuery(ctx,
		`SELECT `+subscriptionPlanColumns+` FROM public.subscription_plans p `+where+
			fmt.Sprintf(` ORDER BY p.sort, p.id LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2),
		listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]*domain.SubscriptionPlan, 0, 16)
	for rows.Next() {
		p, scanErr := scanSubscriptionPlan(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, p)
	}
	return out, total, rows.Err()
}

// planListWhere 套餐列表的唯一 WHERE 构造器（items 与 total 共用）。
func planListWhere(q inputmodel.PlanListQuery) (string, []any) {
	conds := make([]string, 0, 3)
	args := make([]any, 0, 3)
	if q.Name != "" {
		args = append(args, "%"+q.Name+"%")
		conds = append(conds, fmt.Sprintf(`p.name ILIKE $%d`, len(args)))
	}
	if q.Enabled != nil {
		args = append(args, *q.Enabled)
		conds = append(conds, fmt.Sprintf(`p.enabled = $%d`, len(args)))
	}
	if !q.IncludeDeleted {
		conds = append(conds, `p.deleted_at IS NULL`)
	}
	if len(conds) == 0 {
		return "", args
	}
	return "WHERE " + joinAnd(conds), args
}

// joinAnd 用 AND 连接谓词（本文件与 order 面共用，省得每处写 strings.Join）。
func joinAnd(conds []string) string {
	out := ""
	for i, c := range conds {
		if i > 0 {
			out += " AND "
		}
		out += c
	}
	return out
}

// GetPlan 按 id 取套餐（**含软删行**：存量订阅的 plan_id 仍指向它，详情/联表要读得到）。
func (r *Repository) GetPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error) {
	rows, err := r.subQuery(ctx,
		`SELECT `+subscriptionPlanColumns+` FROM public.subscription_plans p WHERE p.id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: subscription plan id=%d", ErrNotFound, id)
	}
	return scanSubscriptionPlan(rows)
}

// CreatePlan 插入套餐（名称唯一冲突 → ErrConflict）。
func (r *Repository) CreatePlan(ctx context.Context, p *domain.SubscriptionPlan) (*domain.SubscriptionPlan, error) {
	if !domain.ValidPeriodKind(p.PeriodKind) {
		return nil, fmt.Errorf("%w: period_kind=%q", ErrInvalidInput, p.PeriodKind)
	}
	rows, err := r.subQuery(ctx,
		`INSERT INTO public.subscription_plans
			(name, description, period_kind, period_count, price, allowance,
			 renew_at_current_price, group_id, concurrency_floor, grace_days, enabled, sort)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		 RETURNING `+subscriptionPlanColumns,
		p.Name, p.Description, p.PeriodKind, p.PeriodCount, p.Price, p.Allowance,
		p.RenewAtCurrentPrice, p.GroupID, p.ConcurrencyFloor, p.GraceDays, p.Enabled, p.Sort)
	if err != nil {
		return nil, subscriptionWriteErr(fmt.Sprintf("create plan %q", p.Name), err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, subscriptionWriteErr("create plan", err)
		}
		return nil, fmt.Errorf("%w: create plan returned no row", domain.ErrInternal)
	}
	return scanSubscriptionPlan(rows)
}

// UpdatePlan 更新套餐可变列（不改 id/created_at；`deleted_at` 只由 SoftDeletePlan 写）。
func (r *Repository) UpdatePlan(ctx context.Context, p *domain.SubscriptionPlan) (*domain.SubscriptionPlan, error) {
	if !domain.ValidPeriodKind(p.PeriodKind) {
		return nil, fmt.Errorf("%w: period_kind=%q", ErrInvalidInput, p.PeriodKind)
	}
	rows, err := r.subQuery(ctx,
		`UPDATE public.subscription_plans p SET
			name = $2, description = $3, period_kind = $4, period_count = $5, price = $6,
			allowance = $7, renew_at_current_price = $8, group_id = $9,
			concurrency_floor = $10, grace_days = $11, enabled = $12, sort = $13,
			updated_at = now()
		 WHERE p.id = $1
		 RETURNING `+subscriptionPlanColumns,
		p.ID, p.Name, p.Description, p.PeriodKind, p.PeriodCount, p.Price, p.Allowance,
		p.RenewAtCurrentPrice, p.GroupID, p.ConcurrencyFloor, p.GraceDays, p.Enabled, p.Sort)
	if err != nil {
		return nil, subscriptionWriteErr(fmt.Sprintf("update plan id=%d", p.ID), err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, subscriptionWriteErr("update plan", err)
		}
		return nil, fmt.Errorf("%w: subscription plan id=%d", ErrNotFound, p.ID)
	}
	return scanSubscriptionPlan(rows)
}

// SoftDeletePlan 软删套餐（`deleted_at = now()`）。**没有硬删入口**：套餐是
// `subscriptions.plan_id` / `subscription_cycles.plan_id` 的 NO ACTION 外键父行
// （0023 文件头不变量 ①）。已软删的行重复删除是幂等的（`deleted_at IS NULL` 谓词
// 命中 0 行不算错）。
func (r *Repository) SoftDeletePlan(ctx context.Context, id int64) error {
	if _, err := r.subExec(ctx,
		`UPDATE public.subscription_plans SET deleted_at = now(), enabled = false, updated_at = now()
		 WHERE id = $1 AND deleted_at IS NULL`, id); err != nil {
		return subscriptionWriteErr(fmt.Sprintf("soft delete plan id=%d", id), err)
	}
	return nil
}

// --- 订阅 ---

// scanSubscription 按 subscriptionColumns 的列序扫描一行。
func scanSubscription(rows rowScanner) (*domain.Subscription, error) {
	var s domain.Subscription
	err := rows.Scan(&s.ID, &s.UserID, &s.PlanID, &s.PeriodKind, &s.PeriodCount, &s.Price,
		&s.Allowance, &s.GroupID, &s.ConcurrencyFloor, &s.GraceDays, &s.Status, &s.Source,
		&s.StartedAt, &s.PeriodStart, &s.PeriodEnd, &s.AnchorDay, &s.AutoRenew,
		&s.CanceledAt, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, err
	}
	// pgx 扫 timestamptz 默认落 time.Local（设计 F7）：所有比较都在绝对时刻上做，
	// 但**出库即归一到 UTC** 可以消灭「同一行在不同进程时区下打印不同」的噪声。
	s.StartedAt = s.StartedAt.UTC()
	s.PeriodStart = s.PeriodStart.UTC()
	s.PeriodEnd = s.PeriodEnd.UTC()
	s.CreatedAt = s.CreatedAt.UTC()
	s.UpdatedAt = s.UpdatedAt.UTC()
	if s.CanceledAt != nil {
		at := s.CanceledAt.UTC()
		s.CanceledAt = &at
	}
	return &s, nil
}

// ListSubscriptions 订阅列表 + 总数（total 与行集同条件，共用 subscriptionListWhere）。
func (r *Repository) ListSubscriptions(ctx context.Context, q inputmodel.SubscriptionListQuery) ([]*domain.Subscription, int64, error) {
	where, args := subscriptionListWhere(q)
	var total int64
	rows, err := r.subQuery(ctx, `SELECT count(*) FROM public.subscriptions s `+where, args...)
	if err != nil {
		return nil, 0, err
	}
	if !rows.Next() {
		err := rows.Err()
		rows.Close() // nolint:errcheck // 已判定无行，关闭错误不改变判决
		if err != nil {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("%w: subscription count returned no row", domain.ErrInternal)
	}
	scanErr := rows.Scan(&total)
	closeErr := rows.Close()
	if scanErr != nil {
		return nil, 0, scanErr
	}
	if closeErr != nil {
		return nil, 0, closeErr
	}

	limit, offset := clampListWindow(q.Limit, q.Offset)
	listArgs := append(append([]any{}, args...), limit, offset)
	rows, err = r.subQuery(ctx,
		`SELECT `+subscriptionColumns+` FROM public.subscriptions s `+where+
			fmt.Sprintf(` ORDER BY s.id DESC LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2),
		listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]*domain.Subscription, 0, 16)
	for rows.Next() {
		s, scanErr := scanSubscription(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		out = append(out, s)
	}
	return out, total, rows.Err()
}

const activeSubscriptionPredicate = `s.status IN ('pending', 'active', 'grace')`

// subscriptionListWhere 订阅列表的唯一 WHERE 构造器（items 与 total 共用）。
func subscriptionListWhere(q inputmodel.SubscriptionListQuery) (string, []any) {
	conds := make([]string, 0, 4)
	args := make([]any, 0, 4)
	if q.UserID != 0 {
		args = append(args, q.UserID)
		conds = append(conds, fmt.Sprintf(`s.user_id = $%d`, len(args)))
	}
	if q.SubscriptionID != nil {
		args = append(args, *q.SubscriptionID)
		conds = append(conds, fmt.Sprintf(`s.id = $%d`, len(args)))
	}
	if q.ActiveOnly {
		conds = append(conds, activeSubscriptionPredicate)
	}
	if q.Status != nil {
		args = append(args, string(*q.Status))
		conds = append(conds, fmt.Sprintf(`s.status = $%d`, len(args)))
	}
	if q.CreatedFrom != nil {
		args = append(args, *q.CreatedFrom)
		conds = append(conds, fmt.Sprintf(`s.created_at >= $%d`, len(args)))
	}
	if q.CreatedTo != nil {
		args = append(args, *q.CreatedTo)
		conds = append(conds, fmt.Sprintf(`s.created_at <= $%d`, len(args)))
	}
	if len(conds) == 0 {
		return "", args
	}
	return "WHERE " + joinAnd(conds), args
}

// GetSubscription 按 id 取订阅；缺失 → ErrNotFound。
func (r *Repository) GetSubscription(ctx context.Context, id int64) (*domain.Subscription, error) {
	return r.subscriptionByID(ctx, id, false)
}

// GetSubscriptionForUpdate 事务内按 id 锁订阅行；缺失 → ErrNotFound。
func (r *Repository) GetSubscriptionForUpdate(ctx context.Context, id int64) (*domain.Subscription, error) {
	return r.subscriptionByID(ctx, id, true)
}

func (r *Repository) subscriptionByID(ctx context.Context, id int64, forUpdate bool) (*domain.Subscription, error) {
	const byID = `SELECT ` + subscriptionColumns + ` FROM public.subscriptions s WHERE s.id = $1`
	query := byID
	if forUpdate {
		query = byID + ` FOR UPDATE`
	}
	sub, err := r.scanOneNullable(ctx, query, id)
	if err == nil && sub == nil {
		return nil, fmt.Errorf("%w: subscription id=%d", ErrNotFound, id)
	}
	return sub, err
}

// GetActiveSubscriptionByUser 某用户当前的活跃订阅（`pending/active/grace`，即
// `subscriptions_one_active_user` 的索引谓词）；没有 → (nil, nil)（"没有"是正常
// 状态，不是 ErrNotFound）。
func (r *Repository) GetActiveSubscriptionByUser(ctx context.Context, userID int64) (*domain.Subscription, error) {
	return r.scanOneNullable(ctx,
		`SELECT `+subscriptionColumns+` FROM public.subscriptions s
		 WHERE s.user_id = $1 AND `+activeSubscriptionPredicate+`
		 ORDER BY s.id DESC LIMIT 1`, userID)
}

// GetActiveSubscriptionForUserForUpdate 事务内锁该用户当前活跃订阅（同
// `GetActiveSubscriptionByUser` 的谓词 + `FOR UPDATE`）：checkout/履约前的
// 「先收敛已存行」必须与随后的写同事务、同一行（设计 F8 的第二处状态写点）。
func (r *Repository) GetActiveSubscriptionForUserForUpdate(ctx context.Context, userID int64) (*domain.Subscription, error) {
	return r.scanOneNullable(ctx,
		`SELECT `+subscriptionColumns+` FROM public.subscriptions s
		 WHERE s.user_id = $1 AND s.status IN ('pending', 'active', 'grace')
		 ORDER BY s.id DESC LIMIT 1 FOR UPDATE`, userID)
}

// scanOneNullable 执行一条「可能有 0 行」的单行读并通过 scanSubscription 扫描。
func (r *Repository) scanOneNullable(ctx context.Context, query string, args ...any) (*domain.Subscription, error) {
	rows, err := r.subQuery(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // nolint:nilnil // 空集由调用方按查询语义处理
	}
	return scanSubscription(rows)
}

// CreateSubscription 插入订阅行（条款快照 + 时间真值）。一人一活跃部分唯一冲突 →
// ErrConflict（checkout 并发双开的兜底闸门之一）。
func (r *Repository) CreateSubscription(ctx context.Context, s *domain.Subscription) (*domain.Subscription, error) {
	if !domain.ValidPeriodKind(s.PeriodKind) {
		return nil, fmt.Errorf("%w: period_kind=%q", ErrInvalidInput, s.PeriodKind)
	}
	rows, err := r.subQuery(ctx,
		`INSERT INTO public.subscriptions
			(user_id, plan_id, period_kind, period_count, price, allowance, group_id,
			 concurrency_floor, grace_days, status, source, started_at, period_start,
			 period_end, anchor_day, auto_renew)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		 RETURNING `+subscriptionColumns,
		s.UserID, s.PlanID, s.PeriodKind, s.PeriodCount, s.Price, s.Allowance, s.GroupID,
		s.ConcurrencyFloor, s.GraceDays, string(s.Status), string(s.Source),
		s.StartedAt.UTC(), s.PeriodStart.UTC(), s.PeriodEnd.UTC(), s.AnchorDay, s.AutoRenew)
	if err != nil {
		return nil, subscriptionWriteErr(fmt.Sprintf("create subscription for user %d", s.UserID), err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, subscriptionWriteErr("create subscription", err)
		}
		return nil, fmt.Errorf("%w: create subscription returned no row", domain.ErrInternal)
	}
	return scanSubscription(rows)
}

// UpdateSubscriptionTerms 只改**当前条款**（设计 §7.5「条款变更 vs 本期覆盖」）：
// 影响后续每期；**不**改当前周期行/授信，**不**改时间真值
// （`started_at/period_start/period_end/anchor_day/anchor_day` 不在此处）。
//
// `plan_id` 在列里：升级（`ChangeSubscription`）换的是**当前套餐**，
// `subscriptions.plan_id` 的语义就是"当前套餐（仅追溯/联表）"；不写它会让详情/报表
// 的联表永远指向被换掉的旧套餐。管理员只改条款（`PatchSubscriptionTerms`）时写回的
// 是读到的同一个值，等价于 no-op——同一个写原语服务两条路径，不必分叉。
func (r *Repository) UpdateSubscriptionTerms(ctx context.Context, s *domain.Subscription) error {
	if !domain.ValidPeriodKind(s.PeriodKind) {
		return fmt.Errorf("%w: period_kind=%q", ErrInvalidInput, s.PeriodKind)
	}
	n, err := r.subExec(ctx,
		`UPDATE public.subscriptions SET
			plan_id = $2, period_kind = $3, period_count = $4, price = $5, allowance = $6,
			group_id = $7, concurrency_floor = $8, grace_days = $9, updated_at = now()
		 WHERE id = $1`,
		s.ID, s.PlanID, s.PeriodKind, s.PeriodCount, s.Price, s.Allowance, s.GroupID,
		s.ConcurrencyFloor, s.GraceDays)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("update subscription terms id=%d", s.ID), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription id=%d", ErrNotFound, s.ID)
	}
	return nil
}

// UpdateSubscriptionActivation 发放成功后推进时间真值与状态（`issue` 的最后一句）：
// `period_start/period_end` 写 `B_n/B_{n+1}`，状态写 `active`。
//
// **`started_at/anchor_day` 不在此处**——锚点永不改写（设计 §7.2 不变量 ①）。
func (r *Repository) UpdateSubscriptionActivation(ctx context.Context, id int64, periodStart, periodEnd time.Time, status domain.SubscriptionStatus) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscriptions
		 SET period_start = $2, period_end = $3, status = $4, updated_at = now()
		 WHERE id = $1`, id, periodStart.UTC(), periodEnd.UTC(), string(status))
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("activate subscription id=%d", id), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription id=%d", ErrNotFound, id)
	}
	return nil
}

// UpdateSubscriptionStatus 单独改 `status`（`recomputeStatus` 的落库点）。
func (r *Repository) UpdateSubscriptionStatus(ctx context.Context, id int64, status domain.SubscriptionStatus) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscriptions SET status = $2, updated_at = now() WHERE id = $1`,
		id, string(status))
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("update subscription status id=%d", id), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription id=%d", ErrNotFound, id)
	}
	return nil
}

// SetAutoRenew 改自动续费开关（用户「不再续订」/ 管理员开关）：只改一列，
// **不**改当前周期、不重算状态（`auto_renew` 是状态派生的输入，下一次
// `recomputeStatus` 自然吸收）。
func (r *Repository) SetAutoRenew(ctx context.Context, id int64, enabled bool) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscriptions SET auto_renew = $2, updated_at = now() WHERE id = $1`,
		id, enabled)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("set auto_renew id=%d", id), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription id=%d", ErrNotFound, id)
	}
	return nil
}

// SetCanceledAt 写终态时间并把 `status` 落成 `canceled`。
//
// **两列必须同时写**：`canceled_at != nil ⇒ 派生状态恒为 canceled`
// （`domain.SubscriptionStatusOf` 的第一条分支）。只写时间会让
// `subscriptions_one_active_user`（谓词是 status ∈ pending/active/grace）仍把这一行
// 算作活跃 ⇒ 紧接着的 checkout 插入 23505（弃单清理/吊销/履约置 canceled 三条路径
// 都会踩）。
func (r *Repository) SetCanceledAt(ctx context.Context, id int64, at time.Time) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscriptions
		 SET canceled_at = $2, status = 'canceled', updated_at = now()
		 WHERE id = $1`, id, at.UTC())
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("cancel subscription id=%d", id), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription id=%d", ErrNotFound, id)
	}
	return nil
}

// subscriptionAbandonedPendingPredicate 是「陈旧 purchase-pending 行」的**唯一**文本
// （spec subscription-sweep §4.1：`CancelAbandonedPurchasePendings` 与 sweep 的
// `ListSweepAbandonedUserIDs` 共用，禁止复制）。
//
// 谓词的宿主表别名恒为 `s`（`subscriptions s`）。语义逐条：
//   - `o.expires_at > now()` 而不是重算 `created_at + ttl`：admin 改 TTL 后两者会分叉
//     （订单创建时 `expires_at = created_at + ttl(当时值)`）；
//   - `o.user_id = s.user_id` 让子查询命中 `orders (user_id, id)` 索引，同时排除
//     "A 的订阅挂着一张 B 的订单"这种脏数据（否则一张错绑的单会让弃单永远清不掉）；
//   - `o.kind = 'subscription'`：充值单不参与订阅名额判定。
const subscriptionAbandonedPendingPredicate = `NOT EXISTS (
		     SELECT 1 FROM public.orders o
		     WHERE o.subscription_id = s.id AND o.kind = 'subscription'
		       AND o.status = 'pending' AND o.user_id = s.user_id
		       AND o.expires_at > now())`

// CancelAbandonedPurchasePendings 弃单清理（spec §1.1：checkout 开始时先收敛陈旧
// `source='purchase'` pending 行）。**一条语句**完成"判定 + 迁移"，返回被取消的行 id
// （调用方据此在同事务里补写 `checkout_abandoned` 事件）。
//
// 谓词逐字照 spec §1：
//
//	NOT EXISTS (SELECT 1 FROM orders o
//	            WHERE o.subscription_id = s.id AND o.kind = 'subscription'
//	              AND o.status = 'pending' AND o.user_id = s.user_id
//	              AND o.expires_at > now())
//
// 三个要点：
//   - 用 `expires_at` 而不是重算 `created_at + ttl`：admin 改 TTL 后两者会分叉
//     （订单创建时 `expires_at = created_at + ttl(当时值)`）；
//   - `o.user_id = s.user_id` 让子查询命中 `orders (user_id, id)` 索引，同时排除
//     "A 的订阅挂着一张 B 的订单"这种脏数据（否则一张错绑的单会让弃单永远清不掉）；
//   - `kind = 'subscription'`：充值单不参与订阅名额判定。
//
// 为什么必须是一条 SQL 而不是"先读 pending 单、再在 Go 里比时间"：两趟往返之间订单
// 可能刚被付款，且会把清理谓词复制到 service 层（spec 要求清理口径只此一处）。
// `status` 与 `canceled_at` 成对写——理由见 `SetCanceledAt`。
//
// # 被取消行的**未决订阅单**也必须一起关掉（0024 契约步，spec subscription-contract §1.1）
//
// 谓词只挑「**没有**有效未决单」的行 ⇒ 被它取消的订阅名下必然挂着一张**已过期**的
// pending 单（`expires_at <= now()`）。这张单不关掉的话，`orders_one_pending_subscription_per_user`
// （`(user_id) WHERE kind='subscription' AND status='pending'`）会挡住紧接着的 checkout
// 新单 ⇒ 用户永远 409。所以本条语句用**数据修改 CTE** 一次做完这些事：
//
//	abandoned := UPDATE subscriptions … RETURNING id   -- 判定 + 迁移（单条谓词）
//	closed    := UPDATE orders SET status='closed' WHERE subscription_id IN (abandoned)
//	stale     := UPDATE orders SET status='closed' WHERE 终态订阅/孤儿（见下一节）
//	SELECT id FROM abandoned                           -- 返回值仍是「被取消的订阅 id」
//
// 数据修改 CTE 在 PG 里**一定执行且执行完**（不因未被外层引用而跳过），各半共享同一个
// 语句快照 ⇒ 不需要第二条往返，也不存在「清理了订阅却没关单」的中间态。只改 `status`：
// `closed` 是终态、不写 `fail_reason`（理由见 `ClosePendingSubscriptionOrders`）。
// `o.subscription_id IS NOT NULL` 是给 0024 那条**部分**索引
// `orders_subscription_slot (… WHERE subscription_id IS NOT NULL)` 的显式谓词——`IN` 在
// 语义上已经蕴含它，但没有这句时 planner 不一定会用部分索引（清理是低频路径，仍然值得
// 让谓词可索引）。
//
// # 已经落在终态的订阅名下的未决单，也要一起关掉（0024 复核轮 F1）
//
// 第二个洞不是「本语句取消的那一行」而是**上一轮/旧版本**留下的：一条订阅早已是
// `canceled`/`expired`（吊销、到期、折算不足、或 0024 之前的弃单清理），但它名下仍挂着
// 一张 pending 单。这条单永远不会被发放（履约对终态只写 `late_payment_manual`），却仍
// 占着 `orders_one_pending_subscription_per_user` 的唯一名额 ⇒ checkout 在 ④c/④d 撞
// 23505、用户**永久 409**（上面的 `closed` 半只覆盖本语句刚取消的行，救不了它）。
// 因此第三条 CTE 把该用户名下「挂在终态订阅上」与「`subscription_id IS NULL` 的孤儿」
// 未决单一起置 `closed`：
//
//	stale := UPDATE orders SET status='closed'
//	         WHERE user_id = $1 AND kind='subscription' AND status='pending'
//	           AND (subscription_id IS NULL
//	                OR EXISTS (SELECT 1 FROM subscriptions s
//	                           WHERE s.id = subscription_id
//	                             AND s.status IN ('canceled','expired')))
//
// 三个边界都要守住：
//   - **只认存储列 `status IN ('canceled','expired')`**：`pending` 是「待支付」的正常
//     流程（当前这次 checkout 的单），`active`/`grace` 是**仍在授予**的订阅——它的未决单
//     是用户正在付的续费单，关掉它等于替用户取消付款（checkout 的 ④b 会在这种用户上
//     返回 409，根本走不到建单）。派生式（周期已过但 `status` 列还没被 sweep 重算的
//     `active` 行）不在这里判：它由 sweep 的终态收口（全槽关单）收掉。
//   - **孤儿（`subscription_id IS NULL`）**：`CreateSubscriptionOrder` 不接受空
//     `subscription_id`，所以这类行只可能是历史/手工数据；它们同样占用户级唯一名额。
//   - **按 `user_id = $1` 收窄**：命中 `orders (user_id, id)` 索引；跨用户脏单不归本次
//     checkout 处置（那是订阅级清理 `ClosePendingSubscriptionOrders` 的职责）。
//
// 两条 orders UPDATE 的谓词**不相交**（`closed` 只碰本语句刚取消的 `pending` 订阅，
// `stale` 只碰快照里已是终态的订阅与孤儿行），因此同一行不会被两条 CTE 各更新一次
// ——PG 对「同语句两次更新同一行」的结果不做承诺，这个不相交是正确性前提。
// 返回值仍只是**被取消的订阅 id**（service 据此写 `checkout_abandoned` 事件；被
// `stale` 关掉的单没有事件——它不是订阅状态迁移，只是订单状态收敛）。
func (r *Repository) CancelAbandonedPurchasePendings(ctx context.Context, userID int64) ([]int64, error) {
	rows, err := r.subQuery(ctx,
		`WITH abandoned AS (
		     UPDATE public.subscriptions s
		     SET status = 'canceled', canceled_at = now(), updated_at = now()
		     WHERE s.user_id = $1 AND s.source = 'purchase' AND s.status = 'pending'
		       AND `+subscriptionAbandonedPendingPredicate+`
		     RETURNING s.id
		 ), closed AS (
		     UPDATE public.orders o SET status = 'closed'
		     WHERE o.kind = 'subscription' AND o.status = 'pending'
		       AND o.subscription_id IS NOT NULL
		       AND o.subscription_id IN (SELECT id FROM abandoned)
		     RETURNING o.id
		 ), stale AS (
		     UPDATE public.orders o SET status = 'closed'
		     WHERE o.user_id = $1 AND o.kind = 'subscription' AND o.status = 'pending'
		       AND (o.subscription_id IS NULL
		            OR EXISTS (SELECT 1 FROM public.subscriptions s
		                        WHERE s.id = o.subscription_id
		                          AND s.status IN ('canceled', 'expired')))
		     RETURNING o.id
		 )
		 SELECT id FROM abandoned`, userID)
	if err != nil {
		return nil, subscriptionWriteErr(fmt.Sprintf("cancel abandoned purchase pendings for user %d", userID), err)
	}
	defer rows.Close()
	out := make([]int64, 0, 1)
	for rows.Next() {
		var id int64
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// --- 周期行 ---

// scanSubscriptionCycle 按 subscriptionCycleColumns 的列序扫描一行。
func scanSubscriptionCycle(rows rowScanner, extra ...any) (*domain.SubscriptionCycle, error) {
	var (
		c           domain.SubscriptionCycle
		changeKind  *string
		closeReason *string
	)
	fields := []any{&c.ID, &c.SubscriptionID, &c.CycleIndex, &c.Segment, &c.PlanID,
		&c.PeriodKind, &c.PeriodCount, &c.Price, &c.Allowance, &c.GroupID,
		&c.ConcurrencyFloor, &c.GraceDays, &c.PeriodStart, &c.PeriodEnd, &c.GrantedAmount,
		&c.ProrationBP, &c.ChargedAmount, &c.CreditDiscount, &changeKind, &c.UnusedAmount,
		&c.GrantTempBalanceID, &c.OrderID, &c.IssuedAt, &c.SettledAt, &closeReason}
	if err := rows.Scan(append(fields, extra...)...); err != nil {
		return nil, err
	}
	if changeKind != nil {
		kind := domain.SubscriptionChangeKind(*changeKind)
		c.ChangeKind = &kind
	}
	if closeReason != nil {
		reason := domain.SubscriptionCloseReason(*closeReason)
		c.CloseReason = &reason
	}
	c.PeriodStart = c.PeriodStart.UTC()
	c.PeriodEnd = c.PeriodEnd.UTC()
	c.IssuedAt = c.IssuedAt.UTC()
	if c.SettledAt != nil {
		at := c.SettledAt.UTC()
		c.SettledAt = &at
	}
	return &c, nil
}

// NextCycleIndex 用槽键取最大下标；收口不释放槽，升级段不另占槽。调用方已锁订阅行。
func (r *Repository) NextCycleIndex(ctx context.Context, subID int64) (int, error) {
	rows, err := r.subQuery(ctx, `SELECT COALESCE(MAX(cycle_index)::bigint + 1, 0)
		FROM public.subscription_cycles WHERE subscription_id = $1`, subID)
	if err != nil {
		return 0, err
	}
	next, err := scanSingleCount(rows, "next subscription cycle index")
	return int(next), err
}

// ListCycles 某订阅的周期历史（槽号/段号升序：报表与详情都按发放序读）。
func (r *Repository) ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error) {
	rows, err := r.subQuery(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c
		 WHERE c.subscription_id = $1 ORDER BY c.cycle_index, c.segment`, subID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.SubscriptionCycle, 0, 8)
	for rows.Next() {
		c, scanErr := scanSubscriptionCycle(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListCyclesBySubscriptionIDs 只批读当前页各订阅的完整历史，段序与 ListCycles 一致。
func (r *Repository) ListCyclesBySubscriptionIDs(ctx context.Context, subIDs []int64) (map[int64][]*domain.SubscriptionCycle, error) {
	out := make(map[int64][]*domain.SubscriptionCycle, len(subIDs))
	if len(subIDs) == 0 {
		return out, nil
	}
	rows, err := r.subQuery(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c
		 WHERE c.subscription_id = ANY($1::bigint[]) ORDER BY c.subscription_id, c.cycle_index, c.segment`, subIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c, err := scanSubscriptionCycle(rows)
		if err != nil {
			return nil, err
		}
		out[c.SubscriptionID] = append(out[c.SubscriptionID], c)
	}
	return out, rows.Err()
}

// ListCyclePages 批读本页订阅，每个订阅独立分页。越界时只取末行携带总数和授信 ID；
// 没有周期的订阅不返回行，map 零值即空页。授信先选最新未收口关联，不能按余额是否存在回退。
func (r *Repository) ListCyclePages(ctx context.Context, subIDs []int64, limit, offset int) (map[int64]domain.SubscriptionCyclePage, error) {
	out := make(map[int64]domain.SubscriptionCyclePage, len(subIDs))
	if len(subIDs) == 0 {
		return out, nil
	}
	rows, err := r.subQuery(ctx, `SELECT p.*, n.total, g.grant_temp_balance_id
		FROM unnest($1::bigint[]) AS s(sub_id)
		CROSS JOIN LATERAL (
			SELECT count(*) AS total FROM public.subscription_cycles WHERE subscription_id = s.sub_id
		) n
		LEFT JOIN LATERAL (
			SELECT grant_temp_balance_id FROM public.subscription_cycles
			WHERE subscription_id = s.sub_id AND settled_at IS NULL AND grant_temp_balance_id IS NOT NULL
			ORDER BY cycle_index DESC, segment DESC LIMIT 1
		) g ON true
		CROSS JOIN LATERAL (
			SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles WHERE subscription_id = s.sub_id
			ORDER BY cycle_index DESC, segment DESC LIMIT $2 OFFSET LEAST($3::bigint, GREATEST(n.total - 1, 0))
		) p ORDER BY p.subscription_id, p.cycle_index DESC, p.segment DESC`, subIDs, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var page domain.SubscriptionCyclePage
		c, err := scanSubscriptionCycle(rows, &page.Total, &page.GrantID)
		if err != nil {
			return nil, err
		}
		if int64(offset) < page.Total {
			page.Cycles = append(out[c.SubscriptionID].Cycles, c)
		}
		out[c.SubscriptionID] = page
	}
	return out, rows.Err()
}

// GetOpenCycle 与写面按相同顺序选当前段，但读面不取行锁，零额段也可命中。
func (r *Repository) GetOpenCycle(ctx context.Context, subID int64) (*domain.SubscriptionCycle, error) {
	return r.scanOneCycle(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c
		 WHERE c.subscription_id = $1 AND c.settled_at IS NULL
		 ORDER BY c.cycle_index DESC, c.segment DESC LIMIT 1`, subID)
}

// cycleByKeyArgs 是「按 (subscription_id, cycle_index, segment) 定位」的三参。
func cycleByKeyArgs(subID int64, cycleIndex, segment int) []any {
	return []any{subID, cycleIndex, segment}
}

// GetCycle 按 (订阅, 槽号, 段号) 读周期行（非锁版：详情/报表）；没有 → (nil, nil)。
func (r *Repository) GetCycle(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error) {
	return r.scanOneCycle(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c
		 WHERE c.subscription_id = $1 AND c.cycle_index = $2 AND c.segment = $3`,
		cycleByKeyArgs(subID, cycleIndex, segment)...)
}

// GetCycleForUpdate 事务内按 (订阅, 槽号, 段号) 锁周期行（履约的「同槽已有 cycle」
// 判定与 closeCycle 的行锁原语）；没有 → (nil, nil)。
func (r *Repository) GetCycleForUpdate(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error) {
	return r.scanOneCycle(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c
		 WHERE c.subscription_id = $1 AND c.cycle_index = $2 AND c.segment = $3 FOR UPDATE`,
		cycleByKeyArgs(subID, cycleIndex, segment)...)
}

// GetOpenCycleForUpdate 事务内锁「最近一个未收口周期」（`settled_at IS NULL` 谓词
// **必须在 WHERE 里**、LIMIT 之外——放进外层会让"已全部收口"退化成"锁到已收口行"，
// 然后 closeCycle 静默返回既存值，永远收不掉下一期）。
func (r *Repository) GetOpenCycleForUpdate(ctx context.Context, subID int64) (*domain.SubscriptionCycle, error) {
	return r.scanOneCycle(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c
		 WHERE c.subscription_id = $1 AND c.settled_at IS NULL
		 ORDER BY c.cycle_index DESC, c.segment DESC LIMIT 1 FOR UPDATE`, subID)
}

// scanOneCycle 执行一条「可能有 0 行」的单行读并通过 scanSubscriptionCycle 扫描。
func (r *Repository) scanOneCycle(ctx context.Context, query string, args ...any) (*domain.SubscriptionCycle, error) {
	rows, err := r.subQuery(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, nil // nolint:nilnil // 「该槽没有周期行」是正常状态
	}
	return scanSubscriptionCycle(rows)
}

// InsertCycle 插入周期行（发放幂等闸门）：`ON CONFLICT (subscription_id, cycle_index,
// segment) DO NOTHING RETURNING id`。返回 `(id, true)` = 本次真的建了行；
// `(0, false)` = 该槽已有行（**不是错误**，调用方按 already 处理）。
func (r *Repository) InsertCycle(ctx context.Context, c *domain.SubscriptionCycle) (int64, bool, error) {
	if !domain.ValidPeriodKind(c.PeriodKind) {
		return 0, false, fmt.Errorf("%w: period_kind=%q", ErrInvalidInput, c.PeriodKind)
	}
	var changeKind *string
	if c.ChangeKind != nil {
		s := string(*c.ChangeKind)
		changeKind = &s
	}
	rows, err := r.subQuery(ctx,
		`INSERT INTO public.subscription_cycles
			(subscription_id, cycle_index, segment, plan_id, period_kind, period_count,
			 price, allowance, group_id, concurrency_floor, grace_days, period_start,
			 period_end, granted_amount, proration_bp, charged_amount, credit_discount,
			 change_kind, order_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		 ON CONFLICT (subscription_id, cycle_index, segment) DO NOTHING
		 RETURNING id`,
		c.SubscriptionID, c.CycleIndex, c.Segment, c.PlanID, c.PeriodKind, c.PeriodCount,
		c.Price, c.Allowance, c.GroupID, c.ConcurrencyFloor, c.GraceDays,
		c.PeriodStart.UTC(), c.PeriodEnd.UTC(), c.GrantedAmount, c.ProrationBP,
		c.ChargedAmount, c.CreditDiscount, changeKind, c.OrderID)
	if err != nil {
		return 0, false, subscriptionWriteErr(
			fmt.Sprintf("insert cycle sub=%d n=%d seg=%d", c.SubscriptionID, c.CycleIndex, c.Segment), err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, false, subscriptionWriteErr("insert cycle", err)
		}
		return 0, false, nil // ON CONFLICT DO NOTHING：该槽已发放
	}
	var id int64
	if err := rows.Scan(&id); err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// SetCycleGrant 回填 `grant_temp_balance_id`（发放的第三句，**必须**回填：
// closeCycle 靠它锁授信行读 `unused_amount`）。
func (r *Repository) SetCycleGrant(ctx context.Context, cycleID, tempID int64) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscription_cycles SET grant_temp_balance_id = $2 WHERE id = $1`,
		cycleID, tempID)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("set cycle grant id=%d", cycleID), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription cycle id=%d", ErrNotFound, cycleID)
	}
	return nil
}

// SetCycleSettled 收口周期行（`closeCycle` 的一次性写）：
// `WHERE id=$1 AND settled_at IS NULL RETURNING granted_amount, close_reason, unused_amount`。
//
// 0 行（已收口）⇒ **不再写**，回读同一行的既存三列并返回 `Applied=false`——
// 这就是 closeCycle 的幂等语义（重放不二次零化授信、不改写报表快照）。
// 同一事务连接上回读，不额外加锁（本事务此前已用 `FOR UPDATE` 锁过该行）。
func (r *Repository) SetCycleSettled(ctx context.Context, cycleID int64, reason domain.SubscriptionCloseReason, unused int64) (domain.SubscriptionCycleSettlement, error) {
	if unused < 0 {
		unused = 0
	}
	rows, err := r.subQuery(ctx,
		`UPDATE public.subscription_cycles
		 SET settled_at = now(), close_reason = $2, unused_amount = $3
		 WHERE id = $1 AND settled_at IS NULL
		 RETURNING granted_amount, close_reason, unused_amount`,
		cycleID, string(reason), unused)
	if err != nil {
		return domain.SubscriptionCycleSettlement{}, subscriptionWriteErr(
			fmt.Sprintf("settle cycle id=%d", cycleID), err)
	}
	applied := false
	var out domain.SubscriptionCycleSettlement
	if rows.Next() {
		var closeReason string
		if err := rows.Scan(&out.Granted, &closeReason, &out.Unused); err != nil {
			rows.Close() // nolint:errcheck // 扫描失败，错误已确定
			return domain.SubscriptionCycleSettlement{}, err
		}
		out.Reason = domain.SubscriptionCloseReason(closeReason)
		out.Applied = true
		applied = true
	}
	if err := rows.Err(); err != nil {
		rows.Close() // nolint:errcheck // 迭代失败，错误已确定
		return domain.SubscriptionCycleSettlement{}, err
	}
	if err := rows.Close(); err != nil {
		return domain.SubscriptionCycleSettlement{}, err
	}
	if applied {
		return out, nil
	}
	// 重放：读既存收口值（同一事务连接；行已被本事务的 FOR UPDATE 锁住）。
	existing, err := r.scanOneCycle(ctx,
		`SELECT `+subscriptionCycleColumns+` FROM public.subscription_cycles c WHERE c.id = $1`, cycleID)
	if err != nil {
		return domain.SubscriptionCycleSettlement{}, err
	}
	if existing == nil {
		return domain.SubscriptionCycleSettlement{}, fmt.Errorf("%w: subscription cycle id=%d", ErrNotFound, cycleID)
	}
	if existing.CloseReason == nil {
		// 0 行且 close_reason 仍为 NULL：唯一可能是行在本次 UPDATE 期间被删除
		// （CASCADE）或 0023 的配对 CHECK 被绕过。显式报错而不是编一个原因。
		return domain.SubscriptionCycleSettlement{}, fmt.Errorf(
			"%w: subscription cycle id=%d settled without close_reason", domain.ErrInternal, cycleID)
	}
	return domain.SubscriptionCycleSettlement{
		Applied: false, Granted: existing.GrantedAmount,
		Unused: existing.UnusedAmount, Reason: *existing.CloseReason,
	}, nil
}

// UpdateCycleGranted 只改本期 `granted_amount`（管理员「改本期」；条款不动）。
func (r *Repository) UpdateCycleGranted(ctx context.Context, cycleID, granted int64) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscription_cycles SET granted_amount = $2 WHERE id = $1`, cycleID, granted)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("update cycle granted id=%d", cycleID), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription cycle id=%d", ErrNotFound, cycleID)
	}
	return nil
}

// UpdateCycleUpgrade 升级段的**一次性写齐**（`change_kind/proration_bp/granted_amount/
// credit_discount/charged_amount/grant_temp_balance_id/order_id`）。
//
// 为什么再一次写而不是逐列 UPDATE：升级的七个值必须同生同灭——分七次写会在中途
// 失败时留下「已收钱但没记折抵」的周期行（对账直接错）。同理调用方必须在
// `InsertCycle` 之后立刻调用它（同一事务）。
func (r *Repository) UpdateCycleUpgrade(ctx context.Context, cycleID int64, changeKind string, bp int, granted, discount, charged int64, tempID *int64, orderID *int64) error {
	n, err := r.subExec(ctx,
		`UPDATE public.subscription_cycles SET
			change_kind = $2, proration_bp = $3, granted_amount = $4,
			credit_discount = $5, charged_amount = $6,
			grant_temp_balance_id = $7, order_id = $8
		 WHERE id = $1`,
		cycleID, changeKind, bp, granted, discount, charged, tempID, orderID)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("update cycle upgrade id=%d", cycleID), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: subscription cycle id=%d", ErrNotFound, cycleID)
	}
	return nil
}

// --- 授信行（temp_balances）：只做订阅侧的四种原语 ---

// CreateTempBalanceReturningID 插入授信行并返回 id（发放的第二句；`note` 是
// `sub:<id>:<n>` 溯源串，`expires_at` = 周期末——**作废由到期自然发生**，
// 收口不清零，设计 D2）。
func (r *Repository) CreateTempBalanceReturningID(ctx context.Context, userID, amount int64, expiresAt *time.Time, note *string) (int64, error) {
	rows, err := r.subQuery(ctx,
		`INSERT INTO public.temp_balances (user_id, amount, expires_at, note, created_at)
		 VALUES ($1, $2, $3, $4, now()) RETURNING id`,
		userID, amount, utcPtr(expiresAt), note)
	if err != nil {
		return 0, subscriptionWriteErr(fmt.Sprintf("create temp balance for user %d", userID), err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, subscriptionWriteErr("create temp balance", err)
		}
		return 0, fmt.Errorf("%w: create temp balance returned no row", domain.ErrInternal)
	}
	var id int64
	if err := rows.Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// LockTempBalanceAmount 事务内锁授信行并读当前金额（`SELECT amount … FOR UPDATE`）。
// **必须在周期行锁之后调用**（锁序 cycles → temp_balances）。
func (r *Repository) LockTempBalanceAmount(ctx context.Context, tempID int64) (int64, error) {
	rows, err := r.subQuery(ctx,
		`SELECT amount FROM public.temp_balances WHERE id = $1 FOR UPDATE`, tempID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%w: temp balance id=%d", ErrNotFound, tempID)
	}
	var amount int64
	if err := rows.Scan(&amount); err != nil {
		return 0, err
	}
	return amount, nil
}

// SetTempBalanceAmount 直接落一个新金额（管理员「改本期」的唯一写点：
// `newTempAmount = GREATEST(0, 锁读值 + delta)` 由 service 算好传入）。
func (r *Repository) SetTempBalanceAmount(ctx context.Context, tempID, amount int64) error {
	n, err := r.subExec(ctx,
		`UPDATE public.temp_balances SET amount = $2 WHERE id = $1`, tempID, amount)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("set temp balance amount id=%d", tempID), err)
	}
	if n == 0 {
		return fmt.Errorf("%w: temp balance id=%d", ErrNotFound, tempID)
	}
	return nil
}

// ZeroTempBalance 作废一笔授信（吊销/升级的旧授信）：`SET amount = 0, expires_at = now()`
// ——**两列一起写**。升级明确要求旧授信"立即失效"（设计 §7.5：`grant.expires_at=now,
// amount=0`），吊销只要求零化；两列同写对两者都成立，且让这一行在任何按时间读的读者
// （`tempbalance_active_grant` 的部分索引谓词 `amount > 0`、以及任何 `expires_at` 判断）
// 眼里立刻失效，而不是留成"零额但未过期"的暧昧形态。
//
// `WHERE amount > 0` 使重放幂等，**不倒扣**（设计 D5：作废只做 `GREATEST(amount,0) → 0`，
// 不产生负余额；已用掉的额度照实结算，不追缴）。
func (r *Repository) ZeroTempBalance(ctx context.Context, tempID int64) error {
	if _, err := r.subExec(ctx,
		`UPDATE public.temp_balances SET amount = 0, expires_at = now()
		 WHERE id = $1 AND amount > 0`, tempID); err != nil {
		return subscriptionWriteErr(fmt.Sprintf("zero temp balance id=%d", tempID), err)
	}
	return nil
}

// DebitUserBalanceIfEnough 条件扣永久余额（升级的实收）：命中 0 行 = 余额不足
// （`ok=false`），**不是错误**——调用方按 400 `ErrInsufficientBalance` 处理。
//
// 为什么必须条件扣：`UpdateUserBalance` 是无条件加减（会扣成负数）。订阅续费/升级
// 是**预付**，不借钱（设计 D4/§14），与 FEFO 车道"允许透支"是两件事。
//
// 返回扣款后的新余额（`balance_after` 的唯一来源）——不要在别处再读一次 users。
func (r *Repository) DebitUserBalanceIfEnough(ctx context.Context, userID, amount int64) (int64, bool, error) {
	if amount < 0 {
		return 0, false, fmt.Errorf("%w: negative debit %d", ErrInvalidInput, amount)
	}
	rows, err := r.subQuery(ctx,
		`UPDATE public.users SET balance = balance - $2
		 WHERE id = $1 AND balance >= $2
		 RETURNING balance`, userID, amount)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, false, err
		}
		return 0, false, nil // 余额不足
	}
	var balance int64
	if err := rows.Scan(&balance); err != nil {
		return 0, false, err
	}
	return balance, true, nil
}

// utcPtr 把可空时间归一成 UTC 指针（NULL 原样为 nil）。
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// --- 审计事件 ---

// InsertEvent 写一条 `subscription_events`（只增；`detail` 只放非敏感值）。
//
// detail 是 jsonb：按 pgx 的 JSONB codec 送 `string`（与 `probe_rule_repo` 的
// `labels` 同款做法）；nil ⇒ SQL NULL。
//
// `actor_kind` **必须显式给**（`user`/`admin`/`worker`）：DB 有值域 CHECK，空串插进去
// 是 23514（500 形态）；这里先判输入错（400 类）而不是**静默降级成 worker**——审计行
// 一旦把"谁做的"记错，事后无法从数据里分辨（`user` 自助动作与后台 sweep 的混账）。
func (r *Repository) InsertEvent(ctx context.Context, e *domain.SubscriptionEvent) error {
	if e.ActorKind == "" {
		return fmt.Errorf("%w: subscription event %q has empty actor_kind",
			ErrInvalidInput, e.Action)
	}
	var detail any
	if len(e.Detail) > 0 {
		detail = string(e.Detail)
	}
	_, err := r.subExec(ctx,
		`INSERT INTO public.subscription_events
			(subscription_id, cycle_index, action, actor_kind, actor_id, detail, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, now())`,
		e.SubscriptionID, e.CycleIndex, e.Action, string(e.ActorKind), e.ActorID, detail)
	if err != nil {
		return subscriptionWriteErr(fmt.Sprintf("insert subscription event %q", e.Action), err)
	}
	return nil
}

// scanSubscriptionEvent 按 subscriptionEventColumns 的列序扫描一行。
func scanSubscriptionEvent(rows rowScanner, total *int64) (*domain.SubscriptionEvent, error) {
	var (
		e      domain.SubscriptionEvent
		detail []byte
	)
	err := rows.Scan(&e.ID, &e.SubscriptionID, &e.CycleIndex, &e.Action, &e.ActorKind,
		&e.ActorID, &detail, &e.CreatedAt, total)
	if err != nil {
		return nil, err
	}
	if len(detail) > 0 {
		e.Detail = detail
	}
	e.CreatedAt = e.CreatedAt.UTC()
	return &e, nil
}

// ListEvents 某订阅的状态迁移时间线（新事件在前）。limit<=0 → 100，上限 500
// （时间线是有界读面，不做无限回吐）。
func (r *Repository) ListEvents(ctx context.Context, subID int64, limit int) ([]*domain.SubscriptionEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	events, _, err := r.ListEventsPage(ctx, subID, limit, 0)
	return events, err
}

// ListEventsPage 单语句读保留期内仍存在的事件及总数，越界时只用末行携带总数。
func (r *Repository) ListEventsPage(ctx context.Context, subID int64, limit, offset int) ([]*domain.SubscriptionEvent, int64, error) {
	rows, err := r.subQuery(ctx, `WITH scoped AS NOT MATERIALIZED (
		SELECT `+subscriptionEventColumns+` FROM public.subscription_events WHERE subscription_id = $1
	), totals AS (SELECT count(*) AS total FROM scoped)
	SELECT scoped.*, total FROM scoped CROSS JOIN totals
	ORDER BY scoped.id DESC LIMIT $2 OFFSET (SELECT LEAST($3::bigint, GREATEST(total - 1, 0)) FROM totals)`, subID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var total int64
	out := make([]*domain.SubscriptionEvent, 0, 16)
	for rows.Next() {
		e, scanErr := scanSubscriptionEvent(rows, &total)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		if int64(offset) < total {
			out = append(out, e)
		}
	}
	return out, total, rows.Err()
}

const tempBalanceColumns = `id, user_id, amount, expires_at, note, created_at`

// GetTempBalance 按 id 读一笔授信行（详情面）；缺失 → ErrNotFound。
func (r *Repository) GetTempBalance(ctx context.Context, id int64) (*domain.TempBalance, error) {
	rows, err := r.subQuery(ctx, `SELECT `+tempBalanceColumns+` FROM public.temp_balances WHERE id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: temp balance id=%d", ErrNotFound, id)
	}
	return scanTempBalance(rows)
}

// GetUserTempBalancesByIDs 只读本人的关联授信。周期上的引用不是外键，缺行不报错。
func (r *Repository) GetUserTempBalancesByIDs(ctx context.Context, userID int64, ids []int64) (map[int64]*domain.TempBalance, error) {
	out := make(map[int64]*domain.TempBalance, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.subQuery(ctx, `SELECT `+tempBalanceColumns+` FROM public.temp_balances
		WHERE user_id = $1 AND id = ANY($2::bigint[])`, userID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		g, err := scanTempBalance(rows)
		if err != nil {
			return nil, err
		}
		out[g.ID] = g
	}
	return out, rows.Err()
}

func scanTempBalance(rows rowScanner) (*domain.TempBalance, error) {
	var t domain.TempBalance
	if err := rows.Scan(&t.ID, &t.UserID, &t.Amount, &t.ExpiresAt, &t.Note, &t.CreatedAt); err != nil {
		return nil, err
	}
	t.CreatedAt = t.CreatedAt.UTC()
	if t.ExpiresAt != nil {
		at := t.ExpiresAt.UTC()
		t.ExpiresAt = &at
	}
	return &t, nil
}

// --- sweep 候选集（spec subscription-sweep §4.1） ---
//
// 三条列表查询只是「这一轮该看哪些 id」的**有界候选集**（单趟 `LIMIT`，不靠 cursor
// loop）：真正的判据在 service 的**每订阅事务**里复核一次——跨实例并发的唯一防线是
// 「先锁订阅行 + 事务内复核 + 周期唯一键」，不是这里的 SELECT（SELECT 与事务之间
// 行可能已被别的实例处理掉）。
//
// 三个谓词与设计 §7.1 的三个 sweep 分支一一对应，**不得**在 service 里复制（复制会
// 造出第二份真值：改了这里的谓词而漏改 Go 侧，候选集与事务内复核就会分叉）。

// subscriptionSweepBatchLimitMax 单趟批量的硬上限（防御：调用方传错不该拖全表）。
// service 侧常量是 200（spec §1.3），这里只做值域夹取，不改变语义。
const subscriptionSweepBatchLimitMax = 1000

// clampSweepLimit 把批量夹到 (0, 1000]（<=0 ⇒ 200，与 service 的默认批一致）。
func clampSweepLimit(limit int) int {
	switch {
	case limit <= 0:
		return 200
	case limit > subscriptionSweepBatchLimitMax:
		return subscriptionSweepBatchLimitMax
	}
	return limit
}

// sweepActivationIDsSQL 动作 A 的候选：**排期到点 / 已付首单**尚未发放过的订阅。
//
//   - `started_at <= now`：锚点已到（管理员排期到将来的行不在这里）；
//   - `NOT EXISTS(cycle)`：从未发放过任何周期（**不看派生 status**——设计 §7.1 的 v9
//     漏洞：锚点在过去的订阅派生不出 `pending`）；
//   - `status NOT IN ('expired','canceled')`：终态不复活（重购=新行）；
//   - `source='admin' OR EXISTS(paid order 同用户)`：采购行必须有**同用户**的已付单
//     （D2a 跨用户越权守卫：A 的订阅挂 B 的订单不得据此发放）。
const sweepActivationIDsSQL = `SELECT s.id FROM public.subscriptions s
 WHERE s.started_at <= $1 AND s.canceled_at IS NULL
   AND s.status NOT IN ('expired', 'canceled')
   AND NOT EXISTS (SELECT 1 FROM public.subscription_cycles c WHERE c.subscription_id = s.id)
   AND (s.source = 'admin' OR EXISTS (
         SELECT 1 FROM public.orders o
         WHERE o.subscription_id = s.id AND o.status = 'paid' AND o.user_id = s.user_id))
 ORDER BY s.id
 LIMIT $2`

// B 独占已有周期的自动续费（含已结清周期、宽限用尽和本轮未扫到的行）；C 只收其余到期行。
const sweepDue = `s.canceled_at IS NULL AND s.period_end <= $1`
const sweepRenewalOwner = `(s.auto_renew AND s.status IN ('active', 'grace')
   AND EXISTS (SELECT 1 FROM public.subscription_cycles c WHERE c.subscription_id = s.id))`

// 先取上轮末键之后的行，再回卷到 active 队首。排序键随候选返回，不依赖原行仍在。
const sweepRenewalsSQL = `SELECT (s.status = 'grace'), s.period_end, s.id FROM public.subscriptions s
 WHERE ` + sweepDue + ` AND ` + sweepRenewalOwner + `
 ORDER BY ($5::bigint <> 0 AND ((s.status = 'grace'), s.period_end, s.id) <= ($3, $4, $5)),
          (s.status = 'grace'), s.period_end, s.id
 LIMIT $2`

// sweepExpiryIDsSQL 动作 C 的候选：到期 / 宽限用尽（终态收口）。
//
//   - 已终态和归动作 B 处理的行不命中；
//   - `NOT (source='purchase' AND status='pending')`：**待支付**的采购行不是到期，
//     由订单驱动（弃单清理负责），不得被收口；
//   - `auto_renew=false OR now >= period_end + grace_days`：关掉自动续费 = 期末即到期
//     （不白拿宽限）；开着则要等宽限用尽。
const sweepExpiryIDsSQL = `SELECT s.id FROM public.subscriptions s
 WHERE ` + sweepDue + ` AND NOT ` + sweepRenewalOwner + `
   AND s.status NOT IN ('expired', 'canceled')
   AND NOT (s.source = 'purchase' AND s.status = 'pending')
   AND (NOT s.auto_renew OR $1 >= s.period_end + make_interval(days => s.grace_days))
 ORDER BY s.period_end, s.id
 LIMIT $2`

// sweepAbandonedUserIDsSQL 动作 D 的候选：**该用户**有至少一行陈旧 purchase-pending。
//
// 清理语句本身是 D2a 的 `CancelAbandonedPurchasePendings`（按 userID 的单条 UPDATE），
// 谓词与本查询共用 `subscriptionAbandonedPendingPredicate`（单源，禁复制）。
// `DISTINCT`：同一用户可能挂着多行（一人一活跃索引只在 0024 之后收紧，且 pending 行
// 在索引内——历史上仍可能残留），清理一次够。
const sweepAbandonedUserIDsSQL = `SELECT DISTINCT s.user_id FROM public.subscriptions s
 WHERE s.source = 'purchase' AND s.status = 'pending' AND s.canceled_at IS NULL
   AND ` + subscriptionAbandonedPendingPredicate + `
 ORDER BY s.user_id
 LIMIT $1`

// scanSweepIDs 扫一列 int64（三条候选查询共用）。
func scanSweepIDs(rows *entsql.Rows, what string) ([]int64, error) {
	defer rows.Close()
	out := make([]int64, 0, subscriptionSweepBatchLimitMax/4)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("%s: scan id: %w", what, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// ListSweepActivationIDs 动作 A 的候选 id（有界单趟；谓词见 `sweepActivationIDsSQL`）。
func (r *Repository) ListSweepActivationIDs(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	rows, err := r.subQuery(ctx, sweepActivationIDsSQL, now.UTC(), clampSweepLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list sweep activation ids: %w", err)
	}
	return scanSweepIDs(rows, "list sweep activation ids")
}

// SweepRenewalKey 续费候选的扫描键；零值从 active 队首开始。
type SweepRenewalKey struct {
	IsGrace   bool
	PeriodEnd time.Time
	ID        int64
}

// ListSweepRenewals 动作 B 每轮只取一个有界批。
func (r *Repository) ListSweepRenewals(ctx context.Context, now time.Time, limit int, after SweepRenewalKey) ([]SweepRenewalKey, error) {
	limit = clampSweepLimit(limit)
	rows, err := r.subQuery(ctx, sweepRenewalsSQL, now.UTC(), limit, after.IsGrace, after.PeriodEnd.UTC(), after.ID)
	if err != nil {
		return nil, fmt.Errorf("list sweep renewals: %w", err)
	}
	defer rows.Close()
	keys := make([]SweepRenewalKey, 0, limit)
	for rows.Next() {
		var key SweepRenewalKey
		if err := rows.Scan(&key.IsGrace, &key.PeriodEnd, &key.ID); err != nil {
			return nil, fmt.Errorf("scan sweep renewal: %w", err)
		}
		key.PeriodEnd = key.PeriodEnd.UTC()
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sweep renewals: %w", err)
	}
	return keys, nil
}

// ListSweepExpiryIDs 动作 C 的候选 id（有界单趟，`ORDER BY period_end, id`）。
func (r *Repository) ListSweepExpiryIDs(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	rows, err := r.subQuery(ctx, sweepExpiryIDsSQL, now.UTC(), clampSweepLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list sweep expiry ids: %w", err)
	}
	return scanSweepIDs(rows, "list sweep expiry ids")
}

// ListSweepAbandonedUserIDs 动作 D 的候选用户 id（有界单趟）。
func (r *Repository) ListSweepAbandonedUserIDs(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	rows, err := r.subQuery(ctx, sweepAbandonedUserIDsSQL, clampSweepLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list sweep abandoned user ids: %w", err)
	}
	return scanSweepIDs(rows, "list sweep abandoned user ids")
}

// --- sweep 运维指标（spec subscription-sweep §1.8 / 设计 §12） ---
//
// 四条查询都是**只读计数**，每轮各跑一次（worker 侧失败保留旧值 + Warn）。它们不进
// 事务面：`/ops` 的面板值不是资金真值，读到一个跨毫秒的快照是可接受的。

// subscriptionIssueLagSecondsSQL 续费积压秒数：**只统计 `auto_renew AND
// canceled_at IS NULL AND status IN ('active','grace') AND period_end < now`**
// （设计 §12：不把「不再续订」的历史订阅算进去，否则 lag 恒真）。
//
// `status IN ('active','grace')` 是对设计 §12 字面的**有意偏离**（评审 B 的 M1）：
// 终态行（`expired`/`canceled`）的 `period_end` 恒在过去，计入后 lag 会随库里历史
// 订阅单调增长 ⇒「0 = 无积压」这个面板语义永远不成立（面板只会显示一个越来越大的
// 秒数）。`canceled` 本已由 `canceled_at IS NULL` 排除；`expired` 必须显式排除。
// 代价：一个真卡住的订阅被 sweep 落成 `expired` 之后不再计入 lag——那一刻它不再是
// 「积压」而是「已终止」，归 `expired` 事件与设计 §12 的终止率口径。
const subscriptionIssueLagSecondsSQL = `SELECT COALESCE(MAX(EXTRACT(EPOCH FROM ($1::timestamptz - s.period_end))), 0)::bigint
 FROM public.subscriptions s
 WHERE s.auto_renew AND s.canceled_at IS NULL AND s.status IN ('active', 'grace')
   AND s.period_end < $1::timestamptz`

// SubscriptionIssueLagSeconds 续费积压秒数（0 = 无积压）。
func (r *Repository) SubscriptionIssueLagSeconds(ctx context.Context, now time.Time) (int64, error) {
	rows, err := r.subQuery(ctx, subscriptionIssueLagSecondsSQL, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("subscription issue lag: %w", err)
	}
	return scanSingleCount(rows, "subscription issue lag")
}

// renewalPendingOrderCountSQL 续费未决单数：`cycle_index > 0` 把 **checkout 首单**
// （恒 `cycle_index=0`）排除在外——首单挂起是用户在付款，不是续费失败（m1）。
//
// `JOIN subscriptions … status NOT IN ('expired','canceled')`（评审 B 的 M1）：
// 订阅一旦终态，它的未决续费单永远不会再被 sweep 推进（动作 B 的候选谓词要求
// `status ∈ (active, grace)`）⇒ 计数只增不减，「0 = 无积压」同样失真。内连接同时
// 排除了 `subscription_id IS NULL` 的行（D9 的 `ON DELETE SET NULL` / 未回填的历史单）。
const renewalPendingOrderCountSQL = `SELECT count(*) FROM public.orders o
 JOIN public.subscriptions s ON s.id = o.subscription_id
 WHERE o.kind = 'subscription' AND o.status = 'pending' AND o.cycle_index > 0
   AND s.status NOT IN ('expired', 'canceled')`

// RenewalPendingOrderCount 未决续费单数（等待余额/渠道支付）。
func (r *Repository) RenewalPendingOrderCount(ctx context.Context) (int64, error) {
	rows, err := r.subQuery(ctx, renewalPendingOrderCountSQL)
	if err != nil {
		return 0, fmt.Errorf("renewal pending orders: %w", err)
	}
	return scanSingleCount(rows, "renewal pending orders")
}

// walletCreditAgeSecondsSQL 在用授信的最大账龄（秒）：`amount>0` 且未过期的最老一行。
//
// 它回答的是「钱包快照里最老的活授信有多旧」——回收器停摆/授信泄漏在运维面可见。
// 代价诚实：本谓词**没有覆盖索引**（0022 的部分索引只有 `amount > 0`），大表上是
// 一次回表扫描；实测耗时见 `internal/repository/subscription_pg_test.go` 的
// `TestSweepMetrics_PG`（spec §11 的 100ms 上限）。
const walletCreditAgeSecondsSQL = `SELECT COALESCE(MAX(EXTRACT(EPOCH FROM ($1::timestamptz - t.created_at))), 0)::bigint
 FROM public.temp_balances t
 WHERE t.amount > 0 AND (t.expires_at IS NULL OR t.expires_at > $1::timestamptz)`

// WalletCreditAgeSeconds 在用授信的最大账龄秒数（0 = 没有在用授信）。
func (r *Repository) WalletCreditAgeSeconds(ctx context.Context, now time.Time) (int64, error) {
	rows, err := r.subQuery(ctx, walletCreditAgeSecondsSQL, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("wallet credit age: %w", err)
	}
	return scanSingleCount(rows, "wallet credit age")
}

// scanSingleCount 扫一行一列的 count/标量（指标查询共用）。
func scanSingleCount(rows *entsql.Rows, what string) (int64, error) {
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("%s: %w", what, err)
		}
		return 0, fmt.Errorf("%s: no row", what)
	}
	var n int64
	if err := rows.Scan(&n); err != nil {
		return 0, fmt.Errorf("%s: scan: %w", what, err)
	}
	return n, nil
}

// --- 事件保留期清理（spec subscription-reports §4.3 / 设计 §12） ---

// subscriptionEventsPruneBatchDefault 单批删除行数的缺省值（与 service 的 500 同源：
// 「每轮有界」是保留期清理的关键不变量，批越大持锁/写放大越不可控）。
const subscriptionEventsPruneBatchDefault = 500

// subscriptionEventsPruneBatchMax 单批硬上限（防御：调用方传超大值时不得退化成
// 「一条 DELETE 扫全表」——那是把低频维护变成一次长事务）。
const subscriptionEventsPruneBatchMax = 5000

// subscriptionEventsPruneSQL 保留期清理的唯一语句：删 `created_at < cutoff` 的
// **最老** N 行。
//
// 为什么不是 `DELETE … WHERE created_at < $1`：无界删除在大表上是一条长事务，
// 且一次删光后下一轮无活可做（失去「持续追上」的形态）。`ORDER BY id LIMIT $2`
// 让每轮删除有界、可重放（下一轮继续删最老的），并且走
// `subscription_events_created_at`（0023 已建）做范围扫 + 主键序。
// 只删 `subscription_events`：订阅/周期/订单是账本，永不按保留期删除。
const subscriptionEventsPruneSQL = `DELETE FROM public.subscription_events
 WHERE id IN (SELECT e.id
                FROM public.subscription_events e
               WHERE e.created_at < $1
               ORDER BY e.id
               LIMIT $2)`

// clampSubscriptionEventsPruneBatch 把批量夹到 (0, 5000]（<=0 ⇒ 500）。
func clampSubscriptionEventsPruneBatch(batch int) int {
	switch {
	case batch <= 0:
		return subscriptionEventsPruneBatchDefault
	case batch > subscriptionEventsPruneBatchMax:
		return subscriptionEventsPruneBatchMax
	}
	return batch
}

// PruneSubscriptionEvents 删除 `created_at < cutoff` 的**最多 batch 行**审计事件，
// 返回实际删除行数（spec §4.3；调用方 = sweep 的低频 `pruneEvents` 动作）。
//
// 语义边界：
//   - 只删 `subscription_events`（审计时间线）；账本表（订阅/周期/订单/授信）不受
//     影响——「保留期外事件不可审计」是已声明的代价，不是数据丢失 bug。
//   - 单批有界（默认 500、上限 5000）：返回 batch == 上限即表示「还没删完」，下一轮
//     继续；返回 < batch 即表示保留期内已干净（调用方无需循环）。
//   - 不取 now：cutoff 由 service 按 `subscription.events_retention_days` 算好传入
//     （与「repo 不取 now」的既有纪律一致——业务判据在 service）。
func (r *Repository) PruneSubscriptionEvents(ctx context.Context, cutoff time.Time, batch int) (int64, error) {
	n, err := r.subExec(ctx, subscriptionEventsPruneSQL, cutoff.UTC(), clampSubscriptionEventsPruneBatch(batch))
	if err != nil {
		return 0, fmt.Errorf("prune subscription events: %w", err)
	}
	return n, nil
}
