// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// probe_rule_repo.go 是 probe_rules 的读写面（spec-probe-rules §1.1 / §5.2）。
//
// **raw SQL，无 ent 实体。** 理由与 AttemptLogRepo 同款（attemptlog_repo.go:36-41）：
// 规则是「简单 CRUD + 显式 owner 谓词」，引入 ent schema 要付 codegen + gen -check
// 一致性的成本，而 owner 谓词本来就必须手写——收益不抵成本。
//
// ⚠ owner 谓词**手写在每一条 SQL 里**：pg_scope_fence_test.go 明说仓库的账号作用域
// 「只消费、不设 fence」，忘了拼不会被任何门禁抓到。因此这里刻意把每条语句写成
// 独立常量，让「哪条语句带 owner 谓词」在 diff 里看得见。

import (
	"context"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
)

// ProbeRuleRepo 是 probe_rules 的读写面（raw SQL：无 ent 实体，见文件头）。
type ProbeRuleRepo struct {
	driver dialect.Driver
}

// probeRuleColumns 是 SELECT 的列序（与 scanProbeRule 逐列对应）。
const probeRuleColumns = `id, owner_uid, name, group_id, model, prompt, expect_regex,
	interval_s, enabled, revision, created_at, updated_at`

// probeRuleOwnerScope 报告作用域里「该规则属于谁」。创建路径**不信任请求体**：
// scope.Set 恒落 scope.OwnerUID；!scope.Set（管理面）恒落 0（平台规则）。
func probeRuleOwnerScope(scope domain.AccountScope) int64 {
	if scope.Set {
		return scope.OwnerUID
	}
	return 0
}

// ListProbeRules 列出作用域内全部规则（管理面 = 全量；供应商面 = 本人）。
//
// 不过滤 enabled：管理界面要能看见被停用的规则并重新启用它。worker 侧另有
// ListEnabledProbeRules。
func (r *ProbeRuleRepo) ListProbeRules(ctx context.Context) ([]domain.ProbeRule, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT ` + probeRuleColumns + ` FROM public.probe_rules`
	var args []any
	if scope.Set {
		query += ` WHERE owner_uid = $1`
		args = append(args, scope.OwnerUID)
	}
	query += ` ORDER BY id`
	return r.queryProbeRules(ctx, query, args)
}

// ListEnabledProbeRules 列出**启用的**规则（worker 每 tick 一次调用）。
//
// 跨 owner：worker 是后台任务，没有请求作用域。它按规则自带的 owner_uid 去物化
// 账号集合（§3.2），因此这里刻意**不**读 ctx 作用域——那是给 HTTP 面用的。
func (r *ProbeRuleRepo) ListEnabledProbeRules(ctx context.Context) ([]domain.ProbeRule, error) {
	return r.queryProbeRules(ctx,
		`SELECT `+probeRuleColumns+` FROM public.probe_rules WHERE enabled ORDER BY id`, nil)
}

// GetProbeRule 按 id 取规则（作用域内）。越域/缺失都返回 ErrNotFound——两者对
// 调用方是同一种事实「你看不到这条规则」，区分它们就是一个信息泄露面。
func (r *ProbeRuleRepo) GetProbeRule(ctx context.Context, id int64) (domain.ProbeRule, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT ` + probeRuleColumns + ` FROM public.probe_rules WHERE id = $1`
	args := []any{id}
	if scope.Set {
		query += ` AND owner_uid = $2`
		args = append(args, scope.OwnerUID)
	}
	rules, err := r.queryProbeRules(ctx, query, args)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	if len(rules) == 0 {
		return domain.ProbeRule{}, fmt.Errorf("probe rule %d: %w", id, ErrNotFound)
	}
	return rules[0], nil
}

// CreateProbeRule 建规则。owner_uid 由**作用域**决定（不是入参里的字段）：
// 这是防止供应商越权建别人规则的那一道。
func (r *ProbeRuleRepo) CreateProbeRule(ctx context.Context, in domain.ProbeRule) (domain.ProbeRule, error) {
	owner := probeRuleOwnerScope(domain.AccountScopeFrom(ctx))
	const query = `INSERT INTO public.probe_rules
	(owner_uid, name, group_id, model, prompt, expect_regex, interval_s, enabled, revision)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1)
	RETURNING ` + probeRuleColumns
	rules, err := r.queryProbeRules(ctx, query, []any{
		owner, in.Name, in.GroupID, in.Model, in.Prompt, in.ExpectRegex, in.IntervalS, in.Enabled,
	})
	if err != nil {
		return domain.ProbeRule{}, err
	}
	if len(rules) == 0 {
		return domain.ProbeRule{}, fmt.Errorf("create probe rule: no row returned")
	}
	return rules[0], nil
}

// UpdateProbeRule 整字段更新并推进 revision（任何写操作 +1，spec §1.1）。
//
// revision 自增是**状态格 fencing 的唯一驱动**：改了 prompt/regex 之后旧结论不再
// 可比，必须让状态行失效（重新从第一轮计数）。缺了它，改完 prompt 之后旧的
// 「连续答错 3 次」会立刻把账号标降智——一个纯粹由配置编辑制造的假红。
func (r *ProbeRuleRepo) UpdateProbeRule(ctx context.Context, id int64, in domain.ProbeRule) (domain.ProbeRule, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `UPDATE public.probe_rules SET
	name = $2, group_id = $3, model = $4, prompt = $5, expect_regex = $6,
	interval_s = $7, enabled = $8, revision = revision + 1, updated_at = now()
	WHERE id = $1`
	args := []any{id, in.Name, in.GroupID, in.Model, in.Prompt, in.ExpectRegex, in.IntervalS, in.Enabled}
	if scope.Set {
		query += ` AND owner_uid = $9`
		args = append(args, scope.OwnerUID)
	}
	query += ` RETURNING ` + probeRuleColumns
	rules, err := r.queryProbeRules(ctx, query, args)
	if err != nil {
		return domain.ProbeRule{}, err
	}
	if len(rules) == 0 {
		// UPDATE 命中 0 行只可能是「不存在或越域」——与 GetProbeRule 同一语义。
		return domain.ProbeRule{}, fmt.Errorf("probe rule %d: %w", id, ErrNotFound)
	}
	return rules[0], nil
}

// DeleteProbeRule 删规则（作用域内）。状态行随 probe_rule_state 的
// ON DELETE CASCADE 一起消失——不留孤儿格。
func (r *ProbeRuleRepo) DeleteProbeRule(ctx context.Context, id int64) error {
	scope := domain.AccountScopeFrom(ctx)
	query := `DELETE FROM public.probe_rules WHERE id = $1`
	args := []any{id}
	if scope.Set {
		query += ` AND owner_uid = $2`
		args = append(args, scope.OwnerUID)
	}
	// 影响行数是「作用域真的生效了吗」的唯一证据：一个恒返回成功的实现（不检查
	// 行数）会让越域删除静默成功。
	affected, err := r.execAffected(ctx, query, args)
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("probe rule %d: %w", id, ErrNotFound)
	}
	return nil
}

// CountProbeRules 是 owner 作用域下的规则总数（供应商面配额/列表头用）。
func (r *ProbeRuleRepo) CountProbeRules(ctx context.Context) (int64, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT count(*) FROM public.probe_rules`
	var args []any
	if scope.Set {
		query += ` WHERE owner_uid = $1`
		args = append(args, scope.OwnerUID)
	}
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, rows.Err()
	}
	var n int64
	return n, rows.Scan(&n)
}

// queryProbeRules 执行一条返回 probeRuleColumns 的查询并扫描成切片。
func (r *ProbeRuleRepo) queryProbeRules(ctx context.Context, query string, args []any) ([]domain.ProbeRule, error) {
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ProbeRule, 0, 16)
	for rows.Next() {
		rule, serr := scanProbeRule(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

// scanProbeRule 按 probeRuleColumns 的列序扫描一行。
func scanProbeRule(rows rowScanner) (domain.ProbeRule, error) {
	var rule domain.ProbeRule
	err := rows.Scan(
		&rule.ID, &rule.OwnerUID, &rule.Name, &rule.GroupID, &rule.Model, &rule.Prompt,
		&rule.ExpectRegex, &rule.IntervalS, &rule.Enabled, &rule.Revision,
		&rule.CreatedAt, &rule.UpdatedAt,
	)
	return rule, err
}

// queryRows 走 ent driver 载体的查询（规则表只有 ent driver 一个载体：它没有
// 需要 pgx 专有能力的列——没有数组、没有 COPY；Ring 的 advisory lock 走
// ProbeRuleStateRepo，那边才需要池）。
func (r *ProbeRuleRepo) queryRows(ctx context.Context, query string, args []any) (*probeRuleRows, error) {
	if r.driver == nil {
		return nil, errors.New("probe rule repo: ent driver is not configured")
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return &probeRuleRows{rowScanner: rows, closeFunc: func() { _ = rows.Close() }}, nil
}

// execAffected 执行一条写语句，返回影响行数。
func (r *ProbeRuleRepo) execAffected(ctx context.Context, query string, args []any) (int64, error) {
	if r.driver == nil {
		return 0, errors.New("probe rule repo: ent driver is not configured")
	}
	exe := &entSettleTx{drv: r.driver}
	return exe.ExecAffected(ctx, query, args)
}

// probeRuleRows 是归一化的行集句柄：rowScanner + Close。
//
// 两个载体（*pgx.Rows 与 *entsql.Rows）的 Close 签名不同（pgx 无返回值、entsql
// 返回 error），因此在这里收敛成一个无返回值的 Close——与 billingRows 同款纪律。
type probeRuleRows struct {
	rowScanner
	closeFunc func()
}

// Close 释放行集（幂等语义由底层驱动保证；非事务读路径无可处置的错误）。
func (p *probeRuleRows) Close() { p.closeFunc() }
