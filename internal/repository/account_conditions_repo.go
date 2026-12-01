// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// account_conditions_repo.go 是**账号级条件投影**的唯一聚合实现（spec
// probe-conditions §5.3）：把 probe_rule_state 的观测事实扇出成
// (account_id, probe.availability / probe.assertion) 两行状态格。
//
// 三条纪律（任何一条破了都会留下「永远不刷新」的陈旧行）：
//
//  1. **刷新 = 无条件重算**。不设任何「旧快照」时间戳守卫：probed_at 集合在规则被
//     删/改/停用后会**收缩**，集合的最大值会变小；用单调守卫会把合法的收缩重算当成
//     旧快照永久跳过（v4 的设计缺陷）。正确性由「重算只依赖已提交状态」保证。
//  2. **新鲜度只认 probed_at**。observed_at 会被 AdvanceDueBulk 在「跳过」时推进，
//     用它判新鲜等于把「刚跳过」当成「刚观测过」。
//  3. **type 词表只由 Go 常量以 $4/$5 传入**。SQL 里不出现 `probe.*` 字面量——DB 的
//     CHECK 是兜底，不是第二份定义（A24 的源码门钉住这一点）。
//
// 并发：不保证同账号串行（与 probe_rule_admission.go 的既有口径一致）。交错下最后
// 提交者胜，稳态最坏是某账号条件滞后一个 interval（spec §5.3 / U8 已记录）。

import (
	"context"
	"errors"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/is7qin/c3api/internal/domain"
)

// AccountConditionsRepo 是 account_conditions 的读写面。
//
// 双载体与 ProbeRuleStateRepo 同款（pool 优先，nil 回落 ent driver）：pool 路径能用
// pgx 原生事务，ent 路径用 dialect.Tx——两条都必须能跑，否则 `newPGReposNoPool`
// 那类装配会静默把刷新变成 no-op。
type AccountConditionsRepo struct {
	driver dialect.Driver
	pool   *pgxpool.Pool
}

// probeConditionsFreshSQL 是「fresh 观测」的**唯一**判据，被三条语句共用：条件
// UPSERT、条件 DELETE，以及 labels 的现算投影（`probeConditionsLabelsSQL`）。
//
// fresh = 满足三件事的已提交状态行：
//  1. 属于本批账号（$1）；
//  2. probed_at 非空（真探测过；跳过路径只推进 observed_at）；
//  3. 双向 fencing 通过：rule_revision = 规则当前 revision、identity_revision =
//     账号当前 revision。规则被编辑（revision+1）后旧行自动掉出观测集合 ⇒ 由事件
//     驱动的重算把条件改写成剩余观测的结果（§5.3 语义）。
//
// ⚠ 三处共用它，且共用是**语义要求**不是复用洁癖：
//   - DELETE 也用它判「本批账号是否还有任何 fresh 行」，否则「UPSERT 认为新鲜、
//     DELETE 认为不新鲜」会让条件行在两次刷新之间反复生灭；
//   - labels（`probe.quality=degraded`，§4.3）必须与 items **同源**，否则规则停用
//     （revision+1）后投影删行、labels 仍读旧格 ⇒ 永久错位（P7-F1）。
//
// 投影里的 `r.labels` 与三个计数/时延列（`s.consecutive_failures` /
// `s.consecutive_answer_failures` / `s.latency_ms`）是 label 判据的输入
// （spec probe-labels-picker §4.3(c)），**不是**第二条新鲜度判据——新鲜度仍然只有上面三条。
//
// `r.labels` 取代了 0008 时代的 `s.outcome` 与上一单的 `r.degraded_threshold`：label
// 是**规则声明的数据**，判据必须 join 出**这一行规则的**声明（否则读面就只能用一套
// 硬编码口径）。加列对 UPSERT/DELETE 两处无影响（它们不引用这些列）。
const probeConditionsFreshSQL = `SELECT s.account_id, s.rule_id, r.kind, s.availability_status, s.assertion_status,
       s.error_class, s.preview_truncated, s.probed_at, a.identity_revision,
       r.labels, s.consecutive_failures, s.consecutive_answer_failures, s.latency_ms
  FROM public.probe_rule_state s
  JOIN public.probe_rules r ON r.id = s.rule_id AND s.rule_revision = r.revision
  JOIN public.accounts a    ON a.id = s.account_id AND s.identity_revision = a.identity_revision
 WHERE s.account_id = ANY($1::bigint[]) AND s.probed_at IS NOT NULL`

// probeConditionsLabelsSQL 是 label 判据在**新鲜行源**上的表达（spec probe-labels-picker
// §4.3(c)）：fresh CTE + `CROSS JOIN LATERAL jsonb_each(f.labels)`，与该规格 §4.3(a) 的
// states 过滤谓词是**同一个判据**（只是行源别名换成 `f.` 且坐在 fresh 片段上）。
//
// 参数序：只有 $1=账号 id 数组（fresh 片段）。SQL 里不写任何 label key/value、阈值或
// 事实名以外的东西——①②③④ 四条硬要求与 §4.3(a) 逐条对应（详见
// `probeLabelFilterPredicate` 的注释）：
//   - `jsonb_typeof(l.spec) = 'object'` 与 `jsonb_typeof(l.spec->'when') = 'object'`
//     两道形状硬门（缺任一条，脏 spec 会让该 label **命中全部行**）；
//   - `f.kind = 'answer'` 前置项（陈旧 answer 计数不得命中 answer 类 label）；
//   - 阈值先过 `jsonb_typeof(...) = 'number'` 再 `::numeric`（`'abc'::int` 是 22P02
//     ⇒ 整页 500）。
//
// 输出四列：account_id / label key / label value / rule_id。Go 侧聚合成 map（同 key
// 多值时取最小 rule_id 的声明，spec §11 U2——确定性 tie-break，不是语义优劣判断；
// `ORDER BY … f.rule_id` 让首次写入即胜出）。空结果 = 无 label（合法状态）。
const probeConditionsLabelsSQL = `WITH fresh AS (` + probeConditionsFreshSQL + `)
SELECT f.account_id, l.key, l.spec->>'value' AS label_value, f.rule_id
  FROM fresh f CROSS JOIN LATERAL jsonb_each(f.labels) AS l(key, spec)
 WHERE jsonb_typeof(l.spec) = 'object'
   AND (jsonb_typeof(l.spec->'when') = 'object')
   AND (NOT (l.spec->'when' ? 'min_consecutive_failures')
        OR (jsonb_typeof(l.spec->'when'->'min_consecutive_failures') = 'number'
            AND f.consecutive_failures >= (l.spec->'when'->>'min_consecutive_failures')::numeric))
   AND (NOT (l.spec->'when' ? 'min_consecutive_answer_failures')
        OR (f.kind = 'answer'
            AND jsonb_typeof(l.spec->'when'->'min_consecutive_answer_failures') = 'number'
            AND f.consecutive_answer_failures >= (l.spec->'when'->>'min_consecutive_answer_failures')::numeric))
   AND (NOT (l.spec->'when' ? 'min_latency_ms')
        OR (jsonb_typeof(l.spec->'when'->'min_latency_ms') = 'number'
            AND f.latency_ms >= (l.spec->'when'->>'min_latency_ms')::numeric))
 ORDER BY f.account_id, l.key, f.rule_id`

// probeConditionsUpsertSQL 是一行状态格扇出两行条件的唯一聚合语句（spec §5.3 逐字）。
//
// 参数序（O-1）：$1=accountIDs、$2=latency 超预算文案、$3=preview 截断文案、
// $4=availability type、$5=assertion type。
//
// `'latency'` 是 kind 词表值（DB CHECK probe_rules_kind_chk 兜底），与 CASE 里的
// `'true'/'false'/'unknown'` 同性质：它们是 SQL 的**结构分支**，不是可以漂移的
// 存储词表；真正需要从 Go 传入的是 condition type（会让行变成另一种条件）与两个
// reason 文案（会成为落库的 reason）。$2/$3/$4/$5 因此全部由 Go 传入。
//
// 取值规则（§4.3）：
//   - availability：false ⇒ error_class；否则空（reason 只在否证上有信息量）；
//   - assertion：true ⇒ 空；false ⇒ error_class ?: (kind=latency ? 超预算文案 : 空)；
//     unknown ⇒ error_class ?: 截断文案。
const probeConditionsUpsertSQL = `WITH fresh AS (` + probeConditionsFreshSQL + `),
cells AS (
  SELECT f.account_id, p.type, p.status, f.identity_revision, f.rule_id, f.kind,
         f.error_class, f.preview_truncated,
         MAX(f.probed_at) OVER (PARTITION BY f.account_id, p.type) AS max_probed_at,
         CASE p.status WHEN 'false' THEN 2 WHEN 'unknown' THEN 1 ELSE 0 END AS sev,
         CASE
           WHEN p.type = $4::text THEN (CASE WHEN p.status = 'false' THEN f.error_class ELSE '' END)
           WHEN p.status = 'true'  THEN ''
           WHEN p.status = 'false' THEN (CASE
               WHEN f.error_class <> '' THEN f.error_class
               WHEN f.kind = 'latency' THEN $2::text
               ELSE '' END)
           ELSE COALESCE(NULLIF(f.error_class, ''), $3::text)
         END AS reason
    FROM fresh f
    CROSS JOIN LATERAL (VALUES ($4::text, f.availability_status),
                               ($5::text, f.assertion_status)) AS p(type, status))
INSERT INTO public.account_conditions
      (account_id, type, status, reason, observed_at, last_transition_at, observed_generation)
SELECT DISTINCT ON (account_id, type)
       account_id, type, status, reason, max_probed_at,
       max_probed_at,
       identity_revision
  FROM cells
 ORDER BY account_id, type, sev DESC, rule_id ASC
ON CONFLICT (account_id, type) DO UPDATE SET
  status              = EXCLUDED.status,
  reason              = EXCLUDED.reason,
  observed_at         = EXCLUDED.observed_at,
  observed_generation = EXCLUDED.observed_generation,
  last_transition_at  = CASE WHEN account_conditions.status IS DISTINCT FROM EXCLUDED.status
                             THEN EXCLUDED.observed_at ELSE account_conditions.last_transition_at END`

// probeConditionsDeleteSQL 删掉「本批账号中已经没有任何 fresh 观测」的 probe.* 条件。
//
// 「没有任何 fresh 行」包括两种正常情形：规则被删（行随 CASCADE 消失）、规则被编辑
// 或停用后 revision 不再匹配（旧行被 fencing 排除）。两者都必须让条件行消失，
// 否则读面会长期展示一条派生自不再存在的观测的条件。
const probeConditionsDeleteSQL = `WITH fresh AS (` + probeConditionsFreshSQL + `)
DELETE FROM public.account_conditions c
 WHERE c.account_id = ANY($1::bigint[])
   AND NOT EXISTS (SELECT 1 FROM fresh f WHERE f.account_id = c.account_id)`

// RefreshProbeConditions 重算给定账号的 probe.* 条件（单事务两条语句），返回被删掉
// 的条件行数。
//
// 调用点（spec §5.3 触发点）：① worker 每 tick 批末（本 tick 真探过的账号）；
// ② 规则编辑/删除的历史命中集（事件驱动，覆盖「观测集合收缩」）——两条规则事件
// 路径都由 service 在写事务提交后调用本方法，数据层不自己触发刷新。
// 空入参是 no-op（不查库）：新规则的首个 tick 与「规则没有历史命中」都会走到这里。
func (r *AccountConditionsRepo) RefreshProbeConditions(ctx context.Context, accountIDs []int64) (int64, error) {
	if len(accountIDs) == 0 {
		return 0, nil
	}
	ids := canonicalIDsOf(accountIDs)
	tx, err := r.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.rollback(ctx) // nolint:errcheck // Commit 成功后 rollback 返回 ErrTxDone，忽略
	if _, err := tx.exec(ctx, probeConditionsUpsertSQL, []any{
		ids,
		domain.ProbeReasonLatencyBudgetExceeded,
		domain.ProbeReasonPreviewTruncated,
		domain.ProbeConditionTypeAvailability,
		domain.ProbeConditionTypeAssertion,
	}); err != nil {
		return 0, fmt.Errorf("refresh probe conditions: upsert: %w", err)
	}
	deleted, err := tx.exec(ctx, probeConditionsDeleteSQL, []any{ids})
	if err != nil {
		return 0, fmt.Errorf("refresh probe conditions: delete: %w", err)
	}
	if err := tx.commit(ctx); err != nil {
		return 0, err
	}
	return deleted, nil
}

// ListAccountConditions 按账号读条件投影（快照，批末写入）。
//
// owner 谓词：供应商面只能看见**自己账号**的条件（JOIN accounts 加
// supplier_user_id 收窄）；管理面整行不加。越域/不存在一律返回空切片——
// 「不泄露存在性」（§6）：调用方（service）已经用既有账号读面做过 404，这里只保证
// 「就算调用方漏了，也读不到别人的行」。
//
// 不用 ErrNotFound：条件行是**派生数据**，账号存在但从未被探过时它天然是空的，
// 那个空集合与「账号不存在」在数据面上同形。
func (r *AccountConditionsRepo) ListAccountConditions(ctx context.Context, accountID int64) ([]domain.AccountCondition, error) {
	scope := domain.AccountScopeFrom(ctx)
	query := `SELECT c.account_id, c.type, c.status, c.reason,
       c.observed_at, c.last_transition_at, c.observed_generation
  FROM public.account_conditions c`
	args := []any{accountID}
	if scope.Set {
		query += ` JOIN public.accounts a ON a.id = c.account_id AND a.supplier_user_id = $2`
		args = append(args, scope.OwnerUID)
	}
	query += ` WHERE c.account_id = $1 ORDER BY c.type`
	rows, err := r.queryRows(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.AccountCondition, 0, 2)
	for rows.Next() {
		var c domain.AccountCondition
		if err := rows.Scan(&c.AccountID, &c.Type, &c.Status, &c.Reason,
			&c.ObservedAt, &c.LastTransitionAt, &c.ObservedGeneration); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AccountConditionLabels 读该账号的**现算** label 集合（key → value）。
//
// 判据 = 条件投影用的**同一** fresh 片段（probeConditionsFreshSQL：probed_at 非空 +
// 双向 fencing）+ 该行规则**声明的 labels** 在该行事实上的求值。同源是硬要求：items 与
// labels 若各用一套判据，规则停用/编辑（revision+1）后投影删行而 labels 仍读旧格，
// 差异就不是「≤1 interval 的时间窗」而是**无界**的（P7-F1）。新规格把「降智」这一条
// 判据泛化成「规则声明什么就是什么」之后，同源这条纪律**不变**。
//
// 聚合口径（spec §11 U2）：同一 key 出现多个值时取**最小 rule_id** 的声明——确定性
// tie-break，不是语义优劣判断（SQL 已按 `f.account_id, l.key, f.rule_id` 排序，因此
// 首次写入即胜出）。
//
// 作用域：本方法只回**派生标签**，不返回任何状态行。越域/缺失由调用方
// （`service.GetAccountConditions`）先用既有账号读面变成 404；紧邻的
// ListAccountConditions 另有 owner 谓词兜底。这里不再拼一条 owner 谓词——它挡不住
// 任何新增路径，却会让 labels 与 items 的可见性判据分叉。
//
// 空结果返回**非 nil 空 map**（契约 required，`{}` = 无 label）。
func (r *AccountConditionsRepo) AccountConditionLabels(ctx context.Context, accountID int64) (map[string]string, error) {
	rows, err := r.queryRows(ctx, probeConditionsLabelsSQL, []any{[]int64{accountID}})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string, 2)
	for rows.Next() {
		var rowAccountID, rowRuleID int64
		var key, value string
		if err := rows.Scan(&rowAccountID, &key, &value, &rowRuleID); err != nil {
			return nil, err
		}
		if _, taken := out[key]; taken {
			// 已由更小 rule_id 的声明占位（ORDER BY 保证先到者更小）。
			continue
		}
		out[key] = value
	}
	return out, rows.Err()
}

// —— 事务载体：两条语句必须在同一事务里（§5.3「单事务两条语句」） ——

// conditionsTx 是刷新语句的执行面（pgx 原生事务 / ent dialect 事务各一个实现）。
type conditionsTx interface {
	exec(ctx context.Context, query string, args []any) (int64, error)
	commit(ctx context.Context) error
	rollback(ctx context.Context) error
}

// begin 按载体开事务（pool 优先，nil 回落 ent driver）。
func (r *AccountConditionsRepo) begin(ctx context.Context) (conditionsTx, error) {
	if r.pool != nil {
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return &pgxConditionsTx{tx: tx}, nil
	}
	if r.driver == nil {
		return nil, errors.New("account conditions repo: neither pgx pool nor ent driver is configured")
	}
	tx, err := r.driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &entConditionsTx{tx: tx, drv: &txDriver{drv: r.driver, tx: tx}}, nil
}

// pgxConditionsTx 是 pgx 原生事务载体（生产路径：Repository 挂了池）。
type pgxConditionsTx struct {
	tx pgx.Tx
}

func (t *pgxConditionsTx) exec(ctx context.Context, query string, args []any) (int64, error) {
	tag, err := t.tx.Exec(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (t *pgxConditionsTx) commit(ctx context.Context) error   { return t.tx.Commit(ctx) }
func (t *pgxConditionsTx) rollback(ctx context.Context) error { return t.tx.Rollback(ctx) }

// entConditionsTx 是 ent dialect 事务载体（无池装配：测试与 tx 版 Repository）。
type entConditionsTx struct {
	tx  dialect.Tx
	drv dialect.Driver
}

func (t *entConditionsTx) exec(ctx context.Context, query string, args []any) (int64, error) {
	exe := &entSettleTx{drv: t.drv}
	return exe.ExecAffected(ctx, query, args)
}

func (t *entConditionsTx) commit(context.Context) error   { return t.tx.Commit() }
func (t *entConditionsTx) rollback(context.Context) error { return t.tx.Rollback() }

// queryRows 双载体查询（pool 优先，nil 回落 ent driver）。
func (r *AccountConditionsRepo) queryRows(ctx context.Context, query string, args []any) (*probeRuleRows, error) {
	if r.pool != nil {
		rows, err := r.pool.Query(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		return &probeRuleRows{rowScanner: rows, closeFunc: func() { rows.Close() }}, nil
	}
	if r.driver == nil {
		return nil, errors.New("account conditions repo: neither pgx pool nor ent driver is configured")
	}
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return &probeRuleRows{rowScanner: rows, closeFunc: func() { _ = rows.Close() }}, nil
}
