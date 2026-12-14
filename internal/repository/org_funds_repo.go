// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// org_funds_repo.go 组织**资金轴**持久面（spec 2026-12-12-org-shared-balance
// §3 K7/K8、§7、§10，P3）：钱包 / 应收 / 资金流水 / 成员开关+额度 + 两个装载器。
//
// 与 org_repo.go（政策轴）同一个 *OrgRepo 载体、同一份 driver：资金写面是
// 「多语句同事务」的形态（锁钱包行 → 改 → 插流水），事务归属在**调用方**
// （service.WithTx → TxStore 面），仓储不自开事务——与 ReplaceOrgMembers 同一纪律。
//
// 锁序（K7′，P3 真库裁决冻结）：**org_wallets → organizations(FOR KEY SHARE) →
// org_members → users**（users 永远最后）。资金写原语的**第一条语句**是
// `SELECT … FOR UPDATE` 锁 org_wallets 行；`organizations` 的 KEY SHARE 由
// `INSERT org_balance_logs` 的外键 AFTER ROW 触发器在该语句末尾取得，因此钱包事务
// 的实际序是 `org_wallets → organizations` —— 与 org 结算车道同向。
// 动成员/审计行的事务（budget reset / 成员额度）**必须**由调用方在事务首句
// `LockOrganization` 取 organizations 锚（service.orgFundPolicyTx），否则
// `org_members → organizations` 与 P1 替换写反向成环（真库 40P01）。
// 资金写面**禁止**先锁 organizations 再锁钱包（那是 credit × settle 的 ABBA 形态）。
// 重试（pgretry）只作兜底，正确性凭 K7′ 全序。
//
// 金额单位一律毫分（int64）；`balance >= 0` / `receivables >= 0` 由 DB CHECK 兜底
// （不透支是结构约束，不是校验）。`org_balance_logs.amount` 一律**非负绝对值**，
// 方向由 kind 编码（I/O/WO 三面聚合因此不需要看符号）。

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
)

// orgWalletColumns 组织钱包列序的唯一清单（SELECT/RETURNING 共用）。
const orgWalletColumns = `org_id, balance, receivables, settled_cost_total, updated_at`

// orgBalanceLogColumns 组织流水列序的唯一清单。
const orgBalanceLogColumns = `id, org_id, kind, amount, balance_after, receivables_after,
	covered, last_usage_id, request_key, actor_id, memo, created_at`

// --- 装载器（billing 资金域数据源，spec §10 冻结形状） ---

// LoadOrgFunds 资金域成员事实（spec §10 冻结形状）：
//
//	SELECT m.user_id, m.use_org_balance, m.fallback_personal,
//	       m.spend_limit_millis, m.spend_used_millis, COALESCE(w.balance, 0)
//	FROM org_members m LEFT JOIN org_wallets w ON w.org_id = m.org_id
//	WHERE m.status = 'active' ORDER BY m.org_id
//
// **LEFT JOIN + COALESCE 是安全判据，不是风格**：内连接会把「组织 disabled /
// 钱包行缺失」的成员整行滤掉 ⇒ ResolvePayer 找不到资金事实 ⇒ 组织拒付静默变成
// 扣成员个人余额（review-funds S-N2）。COALESCE 让钱包行缺失（数据损坏）在装载
// 期就有 fail-closed 值（0），而不是把成员行丢掉。
//
// 装载值里的 balance（WalletBalance）只是装载期一致性见证（LEFT JOIN 的投影），
// 热路径余额读 wallets map——后者能被结算后的 SetOrg 原地刷新，装载值不能。
func (r *OrgRepo) LoadOrgFunds(ctx context.Context) ([]domain.OrgFundMember, error) {
	rows, err := r.query(ctx,
		`SELECT m.org_id, m.user_id, m.use_org_balance, m.fallback_personal,
		        m.spend_limit_millis, m.spend_used_millis, COALESCE(w.balance, 0)
		 FROM public.org_members m
		 LEFT JOIN public.org_wallets w ON w.org_id = m.org_id
		 WHERE m.status = 'active'
		 ORDER BY m.org_id`, nil)
	if err != nil {
		return nil, fmt.Errorf("load org funds: %w", err)
	}
	defer rows.Close()
	out := make([]domain.OrgFundMember, 0, 64)
	for rows.Next() {
		var m domain.OrgFundMember
		var walletBalance int64
		if err := rows.Scan(&m.OrgID, &m.UserID, &m.UseOrgBalance, &m.FallbackPersonal,
			&m.SpendLimitMillis, &m.SpendUsedMillis, &walletBalance); err != nil {
			return nil, fmt.Errorf("load org funds: %w", err)
		}
		m.WalletBalance = walletBalance
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load org funds: %w", err)
	}
	return out, nil
}

// LoadOrgWallets 全量组织钱包余额（org_wallets 全表；钱包行恒存在 === 组织记录数，
// org 车道门控与 SetOrg 定向刷新的唯一数据源）。
func (r *OrgRepo) LoadOrgWallets(ctx context.Context) (map[int64]int64, error) {
	rows, err := r.query(ctx, `SELECT org_id, balance FROM public.org_wallets`, nil)
	if err != nil {
		return nil, fmt.Errorf("load org wallets: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]int64, 16)
	for rows.Next() {
		var orgID, balance int64
		if err := rows.Scan(&orgID, &balance); err != nil {
			return nil, fmt.Errorf("load org wallets: %w", err)
		}
		out[orgID] = balance
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load org wallets: %w", err)
	}
	return out, nil
}

// --- 读面（管理面资金面） ---

// GetOrgWallet 单组织钱包；缺失 → ErrNotFound（钱包行恒存在，缺失只剩数据损坏/
// 老库未迁移两种接线问题，必须是 404 而不是伪造 0）。
func (r *OrgRepo) GetOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgWalletColumns+` FROM public.org_wallets WHERE org_id = $1`, []any{orgID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org wallet id=%d", ErrNotFound, orgID)
	}
	return scanOrgWallet(rows)
}

// ListOrgBalanceLogs 组织资金流水（台账；id 降序，limit 上限由 service 钳）。
//
// `offset`：真分页（spec org-member-selfservice S3.1）。缺省 0、负数归零在 service 钳；
// 这里只做「不给负 OFFSET」（PG 会直接报错）。**排序键必须是唯一列 `id`**——按
// `created_at` 分页会在同秒行上翻页重复/漏行，这也是不引入游标分页的前提。
func (r *OrgRepo) ListOrgBalanceLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := r.query(ctx,
		`SELECT `+orgBalanceLogColumns+` FROM public.org_balance_logs
		 WHERE org_id = $1 ORDER BY id DESC LIMIT $2 OFFSET $3`, []any{orgID, limit, offset})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*domain.OrgBalanceLog, 0, limit)
	for rows.Next() {
		var (
			l                    domain.OrgBalanceLog
			covered, lastUsageID sql.NullInt64
			requestKey, memo     sql.NullString
			actorID              sql.NullInt64
		)
		if err := rows.Scan(&l.ID, &l.OrgID, &l.Kind, &l.Amount, &l.BalanceAfter,
			&l.ReceivablesAfter, &covered, &lastUsageID, &requestKey, &actorID, &memo,
			&l.CreatedAt); err != nil {
			return nil, err
		}
		l.Covered = int64Ptr(covered)
		l.LastUsageID = int64Ptr(lastUsageID)
		l.RequestKey = nullStringPtr(requestKey)
		l.ActorID = int64Ptr(actorID)
		l.Memo = nullStringPtr(memo)
		out = append(out, &l)
	}
	return out, rows.Err()
}

// --- 写面原语（**调用方事务内**执行；service 经 WithTx + fundTx 调用） ---

// LockOrganization 组织锚（organizations 行的 FOR UPDATE）：**动 org_members /
// 审计行的成员类事务**的第一条语句（budget reset、成员开关/额度、P4 软删/邀请）；
// 动钱包的事务（credit/debit/write_off/转账）**不得**调用它（钱包必须先行，
// 否则与 org 结算车道的 `org_wallets → organizations` 反向成环）。
// 未找到 → ErrNotFound（service 已有 404 前置读，这里是事务内一致性兜底）。
func (r *OrgRepo) LockOrganization(ctx context.Context, orgID int64) error {
	return r.lockOrganization(ctx, orgID)
}

// CreditOrgWallet 充值（先抵应收、余量入余额）：锁钱包行 → 幂等键检查 →
// 更新钱包 → 写 org_balance_logs(kind=admin_credit|transfer_in)。返回 (钱包后态,
// created=false 表示幂等命中已有 request_key)。金额必须 > 0（service 校验）。
func (r *OrgRepo) CreditOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	if amount <= 0 {
		return nil, false, fmt.Errorf("%w: credit amount must be positive", ErrInvalidInput)
	}
	w, err := r.lockOrgWallet(ctx, orgID)
	if err != nil {
		return nil, false, err
	}
	if replay, err := r.orgFundReplay(ctx, orgID, requestKey); err != nil {
		return nil, false, err
	} else if replay {
		cur, err := r.GetOrgWallet(ctx, orgID)
		return cur, false, err
	}
	toReceivables := min(w.Receivables, amount)
	toBalance := amount - toReceivables
	next := &domain.OrgWallet{
		OrgID:            orgID,
		Balance:          w.Balance + toBalance,
		Receivables:      w.Receivables - toReceivables,
		SettledCostTotal: w.SettledCostTotal,
	}
	if err := r.writeOrgWallet(ctx, next); err != nil {
		return nil, false, err
	}
	if err := r.insertOrgBalanceLog(ctx, orgID, kind, amount, next, requestKey, actorID, memo); err != nil {
		return nil, false, err
	}
	// next.UpdatedAt 已由 writeOrgWallet 用 RETURNING 回填为**本次写入后**的值
	// （此前这里写 `next.UpdatedAt = w.UpdatedAt` 回填旧值——AX7 修掉的失真源）。
	return next, true, nil
}

// DebitOrgWallet 扣款（admin_debit）：锁钱包行 → 幂等键检查 → `balance >= amount`
// 否则 ErrConflict（409，spec §9.1）→ 更新钱包 → 写流水。
func (r *OrgRepo) DebitOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	if amount <= 0 {
		return nil, false, fmt.Errorf("%w: debit amount must be positive", ErrInvalidInput)
	}
	w, err := r.lockOrgWallet(ctx, orgID)
	if err != nil {
		return nil, false, err
	}
	if replay, err := r.orgFundReplay(ctx, orgID, requestKey); err != nil {
		return nil, false, err
	} else if replay {
		cur, err := r.GetOrgWallet(ctx, orgID)
		return cur, false, err
	}
	if w.Balance < amount {
		return nil, false, fmt.Errorf("%w: organization balance insufficient", ErrConflict)
	}
	next := &domain.OrgWallet{
		OrgID:            orgID,
		Balance:          w.Balance - amount,
		Receivables:      w.Receivables,
		SettledCostTotal: w.SettledCostTotal,
	}
	if err := r.writeOrgWallet(ctx, next); err != nil {
		return nil, false, err
	}
	if err := r.insertOrgBalanceLog(ctx, orgID, kind, amount, next, requestKey, actorID, memo); err != nil {
		return nil, false, err
	}
	return next, true, nil
}

// WriteOffOrgWallet 核销应收（write_off）：锁钱包行 → 幂等键检查 →
// `receivables >= amount` 否则 ErrConflict → 更新钱包（只动 receivables）→ 写流水。
func (r *OrgRepo) WriteOffOrgWallet(ctx context.Context, orgID, amount int64, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	if amount <= 0 {
		return nil, false, fmt.Errorf("%w: write-off amount must be positive", ErrInvalidInput)
	}
	w, err := r.lockOrgWallet(ctx, orgID)
	if err != nil {
		return nil, false, err
	}
	if replay, err := r.orgFundReplay(ctx, orgID, requestKey); err != nil {
		return nil, false, err
	} else if replay {
		cur, err := r.GetOrgWallet(ctx, orgID)
		return cur, false, err
	}
	if w.Receivables < amount {
		return nil, false, fmt.Errorf("%w: write-off exceeds organization receivables", ErrConflict)
	}
	next := &domain.OrgWallet{
		OrgID:            orgID,
		Balance:          w.Balance,
		Receivables:      w.Receivables - amount,
		SettledCostTotal: w.SettledCostTotal,
	}
	if err := r.writeOrgWallet(ctx, next); err != nil {
		return nil, false, err
	}
	if err := r.insertOrgBalanceLog(ctx, orgID, domain.OrgBalanceKindWriteOff, amount, next, requestKey, actorID, memo); err != nil {
		return nil, false, err
	}
	return next, true, nil
}

// UpdateOrgMemberFunds 成员资金面（开关/额度）单行 UPDATE（三态指针：nil = 不改）。
//
// **`spend_limit_millis` 写 0（改为不限）时必须同时清 `spend_used_millis`**——
// 逐字照 key_repo.go 的先例（两条理由：①不限时「已用」无意义；②累计语义会把历史
// 消费带进下一次限额）。这条不是可选优化，是两态判据的正确性要求（K8）。
func (r *OrgRepo) UpdateOrgMemberFunds(ctx context.Context, p *domain.OrgMemberFundPatch) (*domain.OrgFundMember, error) {
	sets := make([]string, 0, 4)
	args := make([]any, 0, 4)
	add := func(expr string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf(expr, len(args)))
	}
	if p.UseOrgBalance != nil {
		add("use_org_balance = $%d", *p.UseOrgBalance)
	}
	if p.FallbackPersonal != nil {
		add("fallback_personal = $%d", *p.FallbackPersonal)
	}
	if p.SpendLimitMillis != nil {
		add("spend_limit_millis = $%d", *p.SpendLimitMillis)
		// limit 写 0（改为不限）⇒ 同一语句清累计已用（K8 / key_repo 先例）。
		if *p.SpendLimitMillis == 0 {
			sets = append(sets, "spend_used_millis = 0")
		}
	}
	if len(sets) == 0 {
		return r.getOrgMemberFunds(ctx, p.OrgID, p.UserID)
	}
	sets = append(sets, "updated_at = now()")
	args = append(args, p.OrgID, p.UserID)
	rows, err := r.query(ctx,
		`UPDATE public.org_members SET `+strings.Join(sets, ", ")+
			fmt.Sprintf(" WHERE org_id = $%d AND user_id = $%d", len(args)-1, len(args))+
			` RETURNING org_id, user_id, use_org_balance, fallback_personal,
			            spend_limit_millis, spend_used_millis`, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, p.OrgID, p.UserID)
	}
	return scanOrgFundMember(rows)
}

// ResetOrgMemberBudget 额度重置（owner/admin 动作）：清零 spend_used_millis +
// 写审计行 org_balance_logs(kind='budget_reset', amount=被清掉的已用额)。
//
// 单语句 CTE（FOR UPDATE 锁成员行 → 清零 → 写流水）：prev/upd/log 同事务原子，
// 返回值 = 清零前的 used。P3 没有 org_audit_log（P4 才建），审计落本表是明确选择
// （brief §五允许两条路：P3 落 org_balance_logs 或在 P4 补）。
func (r *OrgRepo) ResetOrgMemberBudget(ctx context.Context, orgID, userID, actorID int64) (int64, error) {
	rows, err := r.query(ctx,
		`WITH prev AS (
			SELECT spend_used_millis AS used FROM public.org_members
			WHERE org_id = $1 AND user_id = $2 FOR UPDATE),
		 upd AS (
			UPDATE public.org_members m SET spend_used_millis = 0, updated_at = now()
			FROM prev p WHERE m.org_id = $1 AND m.user_id = $2
			RETURNING p.used AS prev_used),
		 w AS (
			SELECT balance, receivables FROM public.org_wallets WHERE org_id = $1),
		 log AS (
			INSERT INTO public.org_balance_logs
				(org_id, kind, amount, balance_after, receivables_after, actor_id, memo)
			SELECT $1, $4, u.prev_used, w.balance, w.receivables, $3, 'member budget reset'
			FROM upd u CROSS JOIN w
			RETURNING org_id)
		 SELECT prev_used FROM upd`, []any{orgID, userID, actorID, domain.OrgBalanceKindBudgetReset})
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, orgID, userID)
	}
	var prev int64
	if err := rows.Scan(&prev); err != nil {
		return 0, err
	}
	return prev, nil
}

// --- 回滚前置（0018 down 的**可执行**判据，spec §14） ---

// OrgRollbackPrecondition 0018 回滚前置的两项计数（spec §14 / 0018 down.sql）：
//   - ActiveOrgs：仍有 active 组织 ⇒ 它们仍可能产生 payer_kind='org' 的待结算行；
//   - UnsettledOrgRows：`usage_logs` 里未结算的组织付款行数 ⇒ 回滚后 org 车道不存在，
//     这些行会**永久滞留**（用户两车道是 `payer_kind IS NULL` 正面白名单，不会收编）。
//
// 两项都必须是 0 才允许回滚 0018（先 disable 全部组织、等结算排空）。
// 这是把 down.sql 里的一段散文变成可执行检查：回滚前跑它，非 0 就别回滚。
type OrgRollbackPrecondition struct {
	ActiveOrgs       int64
	UnsettledOrgRows int64
}

// OK 两项计数都为 0 = 回滚前置满足。
func (p OrgRollbackPrecondition) OK() bool { return p.ActiveOrgs == 0 && p.UnsettledOrgRows == 0 }

// Err 前置不满足时返回可读错误（含分项计数；满足时 nil）。
func (p OrgRollbackPrecondition) Err() error {
	if p.OK() {
		return nil
	}
	return fmt.Errorf("org rollback precondition not met: active_orgs=%d unsettled_org_rows=%d (disable all organizations and drain the org settle lane first)",
		p.ActiveOrgs, p.UnsettledOrgRows)
}

// CheckOrgRollbackPrecondition 统计 0018 回滚前置（只读；回滚 runbook 用）。
func (r *OrgRepo) CheckOrgRollbackPrecondition(ctx context.Context) (OrgRollbackPrecondition, error) {
	rows, err := r.query(ctx,
		`SELECT
			(SELECT COUNT(*) FROM public.organizations WHERE "status" = 'active'),
			(SELECT COUNT(*) FROM public.usage_logs WHERE NOT billed AND payer_kind = 'org')`, nil)
	if err != nil {
		return OrgRollbackPrecondition{}, fmt.Errorf("check org rollback precondition: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return OrgRollbackPrecondition{}, fmt.Errorf("check org rollback precondition: %w", err)
		}
		return OrgRollbackPrecondition{}, fmt.Errorf("check org rollback precondition: empty result")
	}
	var p OrgRollbackPrecondition
	if err := rows.Scan(&p.ActiveOrgs, &p.UnsettledOrgRows); err != nil {
		return OrgRollbackPrecondition{}, fmt.Errorf("check org rollback precondition: %w", err)
	}
	return p, nil
}

// --- 内部辅助 ---

// lockOrgWallet 锁组织钱包行（FOR UPDATE）并返回当前值；缺失 → ErrNotFound。
func (r *OrgRepo) lockOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	rows, err := r.query(ctx,
		`SELECT `+orgWalletColumns+` FROM public.org_wallets WHERE org_id = $1 FOR UPDATE`, []any{orgID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org wallet id=%d", ErrNotFound, orgID)
	}
	return scanOrgWallet(rows)
}

// orgFundReplay 幂等键检查（`request_key` 非 nil 且已有同 key 流水 ⇒ 重复请求）。
// 钱包行已 FOR UPDATE 锁住 ⇒ 同组织的并发同-key 请求串行，读后写无竞态；唯一索引
// 仍是纵深防御。
func (r *OrgRepo) orgFundReplay(ctx context.Context, orgID int64, requestKey *string) (bool, error) {
	if requestKey == nil {
		return false, nil
	}
	rows, err := r.query(ctx,
		`SELECT 1 FROM public.org_balance_logs WHERE org_id = $1 AND request_key = $2 LIMIT 1`,
		[]any{orgID, *requestKey})
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

// writeOrgWallet 写钱包绝对值（调用方已持钱包行锁），并把**写入后**的 `updated_at`
// 回填到 w（`RETURNING updated_at`）。
//
// 为什么必须 RETURNING：`org_wallets.updated_at = now()` 是 DB 侧写的值，Go 侧没有
// 第二份来源。此前这里是 `exec`（无 RETURNING）+ 调用方不赋值 ⇒ 管理面 mutation
// 响应契约（OrganizationWallet.updated_at 是 required date-time）返回失真时间：
// credit 回填「更新前」值、debit/write_off 回填零值 `0001-01-01T00:00:00Z`
// （真库探针实测，见 fix-round2 AX7）。时间戳不是安全判据，但它是对外契约字段，
// 失真会让「充值真的生效了吗」这类排查失去唯一的时间锚。
func (r *OrgRepo) writeOrgWallet(ctx context.Context, w *domain.OrgWallet) error {
	rows, err := r.query(ctx,
		`UPDATE public.org_wallets SET balance = $2, receivables = $3, updated_at = now()
		 WHERE org_id = $1 RETURNING updated_at`,
		[]any{w.OrgID, w.Balance, w.Receivables})
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		// 调用方已持钱包行锁（lockOrgWallet 命中）⇒ 这里只可能是并发删行（数据损坏）。
		return fmt.Errorf("%w: org wallet id=%d", ErrNotFound, w.OrgID)
	}
	if err := rows.Scan(&w.UpdatedAt); err != nil {
		return err
	}
	return nil
}

// insertOrgBalanceLog 写一条资金流水（amount 是**非负绝对值**，方向由 kind 编码）。
func (r *OrgRepo) insertOrgBalanceLog(ctx context.Context, orgID int64, kind string, amount int64,
	w *domain.OrgWallet, requestKey *string, actorID *int64, memo *string) error {
	if err := r.exec(ctx,
		`INSERT INTO public.org_balance_logs
			(org_id, kind, amount, balance_after, receivables_after, request_key, actor_id, memo)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		[]any{orgID, kind, amount, w.Balance, w.Receivables,
			anyStringPtr(requestKey), anyInt64Ptr(actorID), anyStringPtr(memo)},
		"insert org balance log"); err != nil {
		return err
	}
	return nil
}

// getOrgMemberFunds 读单个成员资金事实（无变更路径的 PATCH 回显）。
func (r *OrgRepo) getOrgMemberFunds(ctx context.Context, orgID, userID int64) (*domain.OrgFundMember, error) {
	rows, err := r.query(ctx,
		`SELECT org_id, user_id, use_org_balance, fallback_personal,
		        spend_limit_millis, spend_used_millis
		 FROM public.org_members WHERE org_id = $1 AND user_id = $2`, []any{orgID, userID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: org member org=%d user=%d", ErrNotFound, orgID, userID)
	}
	return scanOrgFundMember(rows)
}

// scanOrgWallet 按 orgWalletColumns 列序读一行。
func scanOrgWallet(rows rowScanner) (*domain.OrgWallet, error) {
	var w domain.OrgWallet
	if err := rows.Scan(&w.OrgID, &w.Balance, &w.Receivables, &w.SettledCostTotal, &w.UpdatedAt); err != nil {
		return nil, err
	}
	return &w, nil
}

// scanOrgFundMember 按 UpdateOrgMemberFunds/getOrgMemberFunds 的 RETURNING 列序读。
func scanOrgFundMember(rows rowScanner) (*domain.OrgFundMember, error) {
	var m domain.OrgFundMember
	if err := rows.Scan(&m.OrgID, &m.UserID, &m.UseOrgBalance, &m.FallbackPersonal,
		&m.SpendLimitMillis, &m.SpendUsedMillis); err != nil {
		return nil, err
	}
	return &m, nil
}

// nullStringPtr sql.NullString → *string（NULL 保持 nil）。
func nullStringPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

// int64Ptr sql.NullInt64 → *int64（NULL 保持 nil）。
func int64Ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

// anyStringPtr *string → any（nil 指针必须变成 **nil 接口**才落 SQL NULL：
// 直接塞 typed-nil 指针会让驱动把「nil *string」当值编码，与既有仓储写法
// ——org_repo.go 的 mult 三态——不一致）。
func anyStringPtr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// anyInt64Ptr *int64 → any（同上）。
func anyInt64Ptr(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// --- Repository 门面转发（service.Store / billing.BalanceLoader） ---
//
// 装载器两方法同时服务 billing.BalanceLoader（资金域数据源）；其余是管理面资金面
// （service.OrgFundsStore）的单语句读写。写在事务内的三个原语（Credit/Debit/
// WriteOff）**只**出现在 repository.TxStore 面（service.WithTx 闭包内），
// 常驻门面同样转发是为了签名一致（先例：Repository 的 CreateUser 等）。
func (r *Repository) LockOrganization(ctx context.Context, orgID int64) error {
	return r.Orgs.LockOrganization(ctx, orgID)
}

func (r *Repository) LoadOrgFunds(ctx context.Context) ([]domain.OrgFundMember, error) {
	return r.Orgs.LoadOrgFunds(ctx)
}

func (r *Repository) LoadOrgWallets(ctx context.Context) (map[int64]int64, error) {
	return r.Orgs.LoadOrgWallets(ctx)
}

func (r *Repository) GetOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	return r.Orgs.GetOrgWallet(ctx, orgID)
}

func (r *Repository) ListOrgBalanceLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	return r.Orgs.ListOrgBalanceLogs(ctx, orgID, limit, offset)
}

func (r *Repository) CreditOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	return r.Orgs.CreditOrgWallet(ctx, orgID, amount, kind, requestKey, actorID, memo)
}

func (r *Repository) DebitOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	return r.Orgs.DebitOrgWallet(ctx, orgID, amount, kind, requestKey, actorID, memo)
}

func (r *Repository) WriteOffOrgWallet(ctx context.Context, orgID, amount int64, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error) {
	return r.Orgs.WriteOffOrgWallet(ctx, orgID, amount, requestKey, actorID, memo)
}

func (r *Repository) UpdateOrgMemberFunds(ctx context.Context, p *domain.OrgMemberFundPatch) (*domain.OrgFundMember, error) {
	return r.Orgs.UpdateOrgMemberFunds(ctx, p)
}

func (r *Repository) ResetOrgMemberBudget(ctx context.Context, orgID, userID, actorID int64) (int64, error) {
	return r.Orgs.ResetOrgMemberBudget(ctx, orgID, userID, actorID)
}

// CheckOrgRollbackPrecondition 0018 回滚前置（只读；见 OrgRollbackPrecondition）。
func (r *Repository) CheckOrgRollbackPrecondition(ctx context.Context) (OrgRollbackPrecondition, error) {
	return r.Orgs.CheckOrgRollbackPrecondition(ctx)
}
