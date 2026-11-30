// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// group_price_override_repo.go 是分组级价格覆盖（spec 2026-11-30 group-price-override
// §7.1/§7.2）的持久面。
//
// **raw SQL，无 ent 实体。** 理由与 AttemptLogRepo / ProbeRuleRepo 同款：两张表是
// P1 手写迁移 0008 建的（引 ent schema 要重生成冻结的 0001，见该迁移文件头），
// 而装载/列表/单查一律 INNER JOIN（零子行父行不可见，spec §4.6），本就要手写 SQL。
//
// 语义边界（规格 §7.1）：
//   - 读与组删除清理（ListAll/ListByGroup/Get/DeleteByGroup）走 PricingStore；
//   - 写替换/删除只暴露 tx 版（Lock/Get/Count/Replace/Delete/DeleteByModel），
//     service 永远在 WithTx 闭包内按 Lock→…→Replace/Delete 顺序调用——repository
//     不自开事务，锁与写在同一个事务里（spec §4.5 上限事务化）。
//
// 装载/列表/单查的「零子行父行不可见」由 INNER JOIN 结构性保证：装载侧不需要
// 额外过滤，也不存在「父行在、规则空」的中间态进入快照。

import (
	"context"
	"database/sql"
	"fmt"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
)

// groupPriceOverrideLockNamespace 分组价格覆盖写锁的独立命名空间（高 32 位）。
//
// 与 templateWriteLockNamespace（codex_write.go:23 = 0x4333415049540000）及
// probeRuleLockNamespace（0x7072626c<<32）都不同：advisory lock 键空间是**全局**的，
// 撞 namespace 会让两个无关写面相互阻塞（最坏情况：模板写在等组价写，反向也等）。
// 键 = namespace ^ groupID；groupID 为正且只占低位 ⇒ 键恒落在本 namespace。
const groupPriceOverrideLockNamespace int64 = 0x4750524f00000000 // "GPRO"

// groupPriceOverrideColumns 是 SELECT 的列序（与 scanGroupPriceOverrideRule 逐列
// 对应）。o.mode 可为 NULL；服务层不变量「全局基底存在 ⇒ mode 视为 NULL」只在
// 解析/写面成立，DB 保留陈旧值，读面原样带回（P3 再做投影）。
const groupPriceOverrideColumns = `o.group_id, o.model, o.mode,
	r.id, r.seq, r.service_tier, r.ctx_min, r.ctx_max, r.time_start, r.time_end,
	r.dow_mask, r.mult_bp, r.set_input_per_m, r.set_output_per_m,
	r.set_cache_read_per_m, r.set_cache_creation_per_m, r.set_price_per_call,
	r.set_img_in_tok_per_m, r.set_img_out_tok_per_m, r.set_price_per_image,
	r.created_at, r.updated_at`

// groupPriceOverrideFrom 是三条读语句的唯一 FROM：INNER JOIN 让「父行但零子行」
// 结构性地不可见（spec §4.6/§7.2）。调用方只需追加 WHERE/ORDER BY。
const groupPriceOverrideFrom = ` FROM public.group_price_overrides o
	INNER JOIN public.group_price_override_rules r ON r.override_id = o.id`

// GroupPriceOverrideRepo 分组价格覆盖持久面（raw SQL：无 ent 实体，见文件头）。
type GroupPriceOverrideRepo struct {
	// driver 为 raw SQL 入口（dialect.Driver；WithTx 内为 txDriver，与 ent 构建器
	// 同事务——advisory xact lock 的整个持锁窗口因此与替换写绑定）。
	driver dialect.Driver
}

// --- 读 / 组删除清理（PricingStore 面） ---

// ListAll 装载全部覆盖（定价快照第三路）：父行先建、子行按 seq 追加。
// ORDER BY o.group_id, o.model, r.seq 让「首中即停」的 seq 序在装载期就成立。
func (r *GroupPriceOverrideRepo) ListAll(ctx context.Context) ([]*domain.GroupPriceOverride, error) {
	return r.queryOverrides(ctx,
		`SELECT `+groupPriceOverrideColumns+groupPriceOverrideFrom+` ORDER BY o.group_id, o.model, r.seq`, nil)
}

// ListByGroup 管理面列表：该组全部覆盖（稀疏，无分页——spec §9.1）。
// ORDER BY 与 ListAll/Get 统一为 spec §7.2 的字面（`o.group_id, o.model, r.seq`）：
// 本查询已按 group_id 过滤，首列恒定，保留只为字面一致（评审按 spec 逐字核对）。
func (r *GroupPriceOverrideRepo) ListByGroup(ctx context.Context, groupID int64) ([]*domain.GroupPriceOverride, error) {
	return r.queryOverrides(ctx,
		`SELECT `+groupPriceOverrideColumns+groupPriceOverrideFrom+` WHERE o.group_id = $1 ORDER BY o.group_id, o.model, r.seq`,
		[]any{groupID})
}

// Get 单模型覆盖：无覆盖（或只有零子行父行）→ ErrNotFound。管理面单查/写面
// 校验都用它；返回的 Rules 按 seq 升序且 Model 字段已回填为父行 model。
// ORDER BY 字面与 ListAll/ListByGroup 统一为 spec §7.2（过滤后恒定前缀仅作对齐）。
func (r *GroupPriceOverrideRepo) Get(ctx context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	out, err := r.queryOverrides(ctx,
		`SELECT `+groupPriceOverrideColumns+groupPriceOverrideFrom+` WHERE o.group_id = $1 AND o.model = $2 ORDER BY o.group_id, o.model, r.seq`,
		[]any{groupID, model})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: group=%d model=%q", ErrNotFound, groupID, model)
	}
	return out[0], nil
}

// DeleteByGroup 删该组全部覆盖（组删除清理；FK ON DELETE CASCADE 只兜硬删组，
// 软删组不触发——spec §7.4）。0 行 = 无覆盖，幂等成功。
func (r *GroupPriceOverrideRepo) DeleteByGroup(ctx context.Context, groupID int64) error {
	return r.exec(ctx, `DELETE FROM public.group_price_overrides WHERE group_id = $1`,
		[]any{groupID}, "delete group price overrides")
}

// --- 写面（TxStore 面；只有 tx 版，不自开事务） ---

// LockWrites 事务级 advisory lock：SELECT pg_advisory_xact_lock($1)，键 =
// groupPriceOverrideLockNamespace ^ groupID（**单参 bigint**，先例
// codex_write.go:130-138）。事务结束自动放锁——上限校验（Get→Count→Replace）
// 与替换写因此处在同一个互斥窗口里。锁等待受既有 lock_timeout=5s 约束。
func (r *GroupPriceOverrideRepo) LockWrites(ctx context.Context, groupID int64) error {
	var res sql.Result
	if err := r.driver.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`,
		[]any{groupPriceOverrideLockNamespace ^ groupID}, &res); err != nil {
		return fmt.Errorf("lock group price overrides %d: %w", groupID, err)
	}
	return nil
}

// Count 锁后计数（spec §4.5 ⑤a）：models 用 EXISTS 口径与 INNER JOIN 一致
// （零子行父行不计模型数），rules 只计父行属于本组的子行。
//
// 必须与 Replace 在同一事务内调用：锁只挡住别的组价写，跨组级联删除
// （DeletePriceEntry 不持组锁）存在窄窗口，spec §4.5 已如实登记（最多低计
// ≤16 规则 / ≤1 模型，无错价）。
func (r *GroupPriceOverrideRepo) Count(ctx context.Context, groupID int64) (int64, int64, error) {
	models, err := r.queryCount(ctx,
		`SELECT count(*) FROM public.group_price_overrides o
		 WHERE o.group_id = $1
		   AND EXISTS (SELECT 1 FROM public.group_price_override_rules r WHERE r.override_id = o.id)`,
		groupID)
	if err != nil {
		return 0, 0, err
	}
	rules, err := r.queryCount(ctx,
		`SELECT count(*) FROM public.group_price_override_rules r
		 INNER JOIN public.group_price_overrides o ON o.id = r.override_id
		 WHERE o.group_id = $1`, groupID)
	if err != nil {
		return 0, 0, err
	}
	return models, rules, nil
}

// Replace 整体替换一个 (group, model) 覆盖（tx 版，不自开事务）：ON CONFLICT
// DO UPDATE mode/updated_at RETURNING id → 删旧子行 → 逐条 INSERT 新规则 →
// **同事务回读**持久化行。
//
// mode 由 service 归一后传入（spec §4.5 ④a：全局基底存在 ⇒ nil），repo 不做
// 跨表判定。整个替换在调用方事务里：任一条 INSERT 失败（seq 重复/CHECK/超长
// model）⇒ 整体回滚，旧配置零损伤。
//
// 回读是契约要求（P3 审 I1）：返回对象要给管理面 PUT 响应回显，而
// rules.created_at/updated_at 只有 DB 知道；构造零时间对象会让 PUT 回显与紧随
// 其后的 GET 自相矛盾。INNER JOIN 口径下「零规则」父行不可见，故空规则（生产
// 写面已短路到 Delete，不可达）保持构造回显。
func (r *GroupPriceOverrideRepo) Replace(ctx context.Context, groupID int64, model string,
	mode *domain.PriceMode, rules []*domain.PriceVariant) (*domain.GroupPriceOverride, error) {
	var modeArg any
	if mode != nil {
		modeArg = string(*mode)
	}
	overrideID, err := r.upsertOverride(ctx, groupID, model, modeArg)
	if err != nil {
		return nil, err
	}
	if err := r.exec(ctx, `DELETE FROM public.group_price_override_rules WHERE override_id = $1`,
		[]any{overrideID}, "delete group price override rules"); err != nil {
		return nil, err
	}
	for i, rule := range rules {
		if rule == nil {
			return nil, fmt.Errorf("replace group price override: rule %d is nil", i)
		}
		if err := r.insertRule(ctx, overrideID, rule); err != nil {
			return nil, err
		}
	}
	if len(rules) == 0 {
		return &domain.GroupPriceOverride{GroupID: groupID, Model: model, Mode: mode}, nil
	}
	persisted, err := r.Get(ctx, groupID, model)
	if err != nil {
		return nil, fmt.Errorf("reload replaced group price override: %w", err)
	}
	return persisted, nil
}

// upsertOverride INSERT ... ON CONFLICT DO UPDATE RETURNING id，返回父行 id。
// 必须把 RETURNING 行集**读完并关闭**才能在同一事务连接上发下一条语句。
func (r *GroupPriceOverrideRepo) upsertOverride(ctx context.Context, groupID int64, model string, modeArg any) (int64, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx,
		`INSERT INTO public.group_price_overrides (group_id, model, mode)
		 VALUES ($1, $2, $3)
		 ON CONFLICT (group_id, model) DO UPDATE
		 SET mode = EXCLUDED.mode, updated_at = now()
		 RETURNING id`, []any{groupID, model, modeArg}, rows); err != nil {
		return 0, fmt.Errorf("upsert group price override: %w", err)
	}
	if !rows.Next() {
		err := rows.Err()
		_ = rows.Close()
		if err != nil {
			return 0, fmt.Errorf("upsert group price override: %w", err)
		}
		return 0, fmt.Errorf("upsert group price override: no row returned")
	}
	var overrideID int64
	scanErr := rows.Scan(&overrideID)
	closeErr := rows.Close()
	if scanErr != nil {
		return 0, fmt.Errorf("upsert group price override: %w", scanErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("upsert group price override: %w", closeErr)
	}
	return overrideID, nil
}

// insertRule 插入一条规则子行（列序与上面 SELECT 的可空列一致）。
func (r *GroupPriceOverrideRepo) insertRule(ctx context.Context, overrideID int64, rule *domain.PriceVariant) error {
	var dowMask, multBP any
	if rule.DowMask != nil {
		dowMask = int64(*rule.DowMask)
	}
	if rule.MultBP != nil {
		multBP = int64(*rule.MultBP)
	}
	err := r.exec(ctx,
		`INSERT INTO public.group_price_override_rules
		 (override_id, seq, service_tier, ctx_min, ctx_max, time_start, time_end, dow_mask, mult_bp,
		  set_input_per_m, set_output_per_m, set_cache_read_per_m, set_cache_creation_per_m,
		  set_price_per_call, set_img_in_tok_per_m, set_img_out_tok_per_m, set_price_per_image)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
		[]any{overrideID, rule.Seq, rule.ServiceTier, rule.CtxMin, rule.CtxMax,
			rule.TimeStart, rule.TimeEnd, dowMask, multBP,
			rule.SetInputPerM, rule.SetOutputPerM, rule.SetCacheReadPerM, rule.SetCacheCreationPerM,
			rule.SetPricePerCall, rule.SetImgInTokPerM, rule.SetImgOutTokPerM, rule.SetPricePerImage},
		"insert group price override rule")
	if err != nil {
		return fmt.Errorf("insert rule seq %d: %w", rule.Seq, err)
	}
	return nil
}

// Delete 删除一个 (group, model) 覆盖（tx 版；FK 级联清子行）。0 行 = 无覆盖，
// 幂等成功——管理面 DELETE 语义是「确保不存在」，与 §4.5② 的 rules:[] 删除一致。
func (r *GroupPriceOverrideRepo) Delete(ctx context.Context, groupID int64, model string) error {
	return r.exec(ctx,
		`DELETE FROM public.group_price_overrides WHERE group_id = $1 AND model = $2`,
		[]any{groupID, model}, "delete group price override")
}

// DeleteByModel 删除全部组对某模型的覆盖（DeletePriceEntry 同事务级联，
// spec §7.4）。返回删除的父行数供 service 记日志；子行随 FK 级联消失。
func (r *GroupPriceOverrideRepo) DeleteByModel(ctx context.Context, model string) (int64, error) {
	exe := &entSettleTx{drv: r.driver}
	n, err := exe.ExecAffected(ctx, `DELETE FROM public.group_price_overrides WHERE model = $1`, []any{model})
	if err != nil {
		return 0, fmt.Errorf("delete group price overrides by model: %w", err)
	}
	return n, nil
}

// --- 内部 ---

// queryOverrides 执行一条返回 groupPriceOverrideColumns 的查询并组装覆盖行：
// 同一 (group, model) 的连续行（ORDER BY 保证）聚成一个 GroupPriceOverride，
// Rules 按 seq 升序（查询保证）。空结果返回 nil 切片。
func (r *GroupPriceOverrideRepo) queryOverrides(ctx context.Context, query string, args []any) ([]*domain.GroupPriceOverride, error) {
	rows, err := r.query(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.GroupPriceOverride
	var cur *domain.GroupPriceOverride
	for rows.Next() {
		groupID, model, mode, rule, err := scanGroupPriceOverrideRule(rows)
		if err != nil {
			return nil, err
		}
		if cur == nil || cur.GroupID != groupID || cur.Model != model {
			cur = &domain.GroupPriceOverride{GroupID: groupID, Model: model}
			if mode.Valid {
				pm := domain.PriceMode(mode.String)
				cur.Mode = &pm
			}
			out = append(out, cur)
		}
		cur.Rules = append(cur.Rules, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// scanGroupPriceOverrideRule 按 groupPriceOverrideColumns 列序读一行：父行三列 +
// 子行十九列。规则 Model 回填为父行 model（domain.GroupPriceOverride 不变量）。
//
// 可空列全部过 sql.Null* 再转指针：NULL 是「该条件/效果未配置」的语义，绝不能
// 折成零值（零值 string/0 会被 variantMatches/applyEffect 当成真条件/真效果）。
func scanGroupPriceOverrideRule(rows rowScanner) (int64, string, sql.NullString, *domain.PriceVariant, error) {
	var (
		groupID int64
		model   string
		mode    sql.NullString
		rule    domain.PriceVariant
		tier    sql.NullString
		ctxMin  sql.NullInt64
		ctxMax  sql.NullInt64
		tStart  sql.NullString
		tEnd    sql.NullString
		dow     sql.NullInt64
		mult    sql.NullInt64
		setIn   sql.NullInt64
		setOut  sql.NullInt64
		setCR   sql.NullInt64
		setCC   sql.NullInt64
		setCall sql.NullInt64
		setInI  sql.NullInt64
		setOutI sql.NullInt64
		setImg  sql.NullInt64
	)
	err := rows.Scan(&groupID, &model, &mode, &rule.ID, &rule.Seq, &tier, &ctxMin, &ctxMax,
		&tStart, &tEnd, &dow, &mult, &setIn, &setOut, &setCR, &setCC, &setCall,
		&setInI, &setOutI, &setImg, &rule.CreatedAt, &rule.UpdatedAt)
	if err != nil {
		return 0, "", sql.NullString{}, nil, err
	}
	rule.Model = model
	rule.ServiceTier = nullStrPtr(tier)
	rule.CtxMin = nullInt64Ptr(ctxMin)
	rule.CtxMax = nullInt64Ptr(ctxMax)
	rule.TimeStart = nullStrPtr(tStart)
	rule.TimeEnd = nullStrPtr(tEnd)
	rule.DowMask = nullInt64IntPtr(dow)
	rule.MultBP = nullInt64IntPtr(mult)
	rule.SetInputPerM = nullInt64Ptr(setIn)
	rule.SetOutputPerM = nullInt64Ptr(setOut)
	rule.SetCacheReadPerM = nullInt64Ptr(setCR)
	rule.SetCacheCreationPerM = nullInt64Ptr(setCC)
	rule.SetPricePerCall = nullInt64Ptr(setCall)
	rule.SetImgInTokPerM = nullInt64Ptr(setInI)
	rule.SetImgOutTokPerM = nullInt64Ptr(setOutI)
	rule.SetPricePerImage = nullInt64Ptr(setImg)
	return groupID, model, mode, &rule, nil
}

// nullInt64Ptr 可空 bigint 列 → *int64（NULL = 未配置）。
func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

// nullInt64IntPtr 可空 bigint 列 → *int（domain 的 DowMask/MultBP 是 int；
// DB 只由本次写面写入合法 int 值，手改数据按 64→int 截断语义容忍）。
func nullInt64IntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	out := int(v.Int64)
	return &out
}

// query 执行读语句（ent 驱动载体，ENTSql Rows）。
func (r *GroupPriceOverrideRepo) query(ctx context.Context, query string, args []any) (*entsql.Rows, error) {
	rows := &entsql.Rows{}
	if err := r.driver.Query(ctx, query, args, rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// queryCount 执行单值 count(*) 查询。
func (r *GroupPriceOverrideRepo) queryCount(ctx context.Context, query string, groupID int64) (int64, error) {
	rows, err := r.query(ctx, query, []any{groupID})
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, rows.Err()
	}
	var n int64
	if err := rows.Scan(&n); err != nil {
		return 0, err
	}
	return n, rows.Err()
}

// exec 执行一条写语句（不关心行数）。
func (r *GroupPriceOverrideRepo) exec(ctx context.Context, query string, args []any, what string) error {
	exe := &entSettleTx{drv: r.driver}
	if _, err := exe.ExecAffected(ctx, query, args); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
