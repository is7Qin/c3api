// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// billing_settle_sql.go 结算语句事实源（v2 三车道拓扑，spec-f2opt-settlement
// §〇-b/§一/； 桶级并行 + 失败闭合）：两车道自包含 CTE（SQL 不变）。
// 编排/事务/守卫逻辑见 billing_settle.go；本文件只承载 SQL 文本（纯数据表）。
//
// 桶谓词：batch/temp_pool/spill 各 CTE 追加
// COALESCE(user_id, 0) % $2 = $3（args = [limit, K, bucket]）——桶间 uid 集合
// 不相交 → users/temp_balances 行锁集不相交（无死锁构造性保证）。**Momus 必改
// 落实：裸 user_id 对 NULL 匿名行取模为 NULL → 永不命中任何桶 = 游标永久搁浅，
// 必须 COALESCE 与 batch uid 定义同构。**

// settleBalanceSQL Balance 车道结算语句（§一原设计）：终 SELECT 首行为聚合哨兵
// （uid=-1 恒一行，ORDER BY 置首），其余为 debited/forced 的 (uid,balance_after)
// 定向余额对（Balances.Set 预检新鲜度）。batch 谓词 = NOT billed + billableSQL
// （与 forward.go:463 逐字对应，见 billable_sql.go）+ cost > 0（零价行由
// sweepZeroCost 纯标记退出索引，不走结算车道）。
//
// payer_kind IS NULL 是**正面白名单**（spec 2026-12-12-org-shared-balance §3 K7）：
// 用户车道只结算个人付款行；组织付款行（payer_kind='org'）由 P3 的独立 org 车道
// 消费。写成 `IS DISTINCT FROM 'org'` 会让将来任何第三个 kind 静默落进用户车道
// （扣成员个人余额）——新 kind 出现时必须显式决定归属，宁滞留不错扣。
const settleBalanceSQL = `WITH batch AS (
	SELECT id, COALESCE(user_id, 0) AS uid, cost
	FROM usage_logs
	WHERE NOT billed AND ` + billableSQL + ` AND cost > 0
		AND payer_kind IS NULL
		AND COALESCE(user_id, 0) % $2 = $3
		AND COALESCE(user_id, 0) NOT IN (
			SELECT user_id FROM temp_balances
			WHERE amount > 0 AND (expires_at IS NULL OR expires_at > now()))
	ORDER BY id LIMIT $1),
totals AS (SELECT uid, SUM(cost)::numeric AS delta FROM batch GROUP BY uid),
debited AS (
	UPDATE users u SET balance = u.balance - t.delta
	FROM totals t WHERE u.id = t.uid AND u.balance >= t.delta
	RETURNING u.id AS uid, u.balance AS balance_after, t.delta,
		u.balance_warning_threshold AS threshold, u.email),
forced AS (
	UPDATE users u SET balance = u.balance - t.delta
	FROM totals t WHERE u.id = t.uid AND u.id NOT IN (SELECT uid FROM debited)
	RETURNING u.id AS uid, u.balance AS balance_after, t.delta,
		u.balance_warning_threshold AS threshold, u.email),
changed AS (
	SELECT settled.*,
		threshold > 0 AND balance_after + delta > threshold
			AND balance_after <= threshold AS crossed
	FROM (
		SELECT uid, balance_after, delta, threshold, email FROM debited
		UNION ALL
		SELECT uid, balance_after, delta, threshold, email FROM forced) settled),
od_map AS (
	SELECT uid, TRUE AS od FROM forced
	UNION ALL
	SELECT uid, FALSE AS od FROM debited),
marked AS (
	UPDATE usage_logs l SET billed = TRUE,
		overdraft = COALESCE(q.od, FALSE)
	FROM (
		SELECT b.id, b.uid, m.od
		FROM batch b LEFT JOIN od_map m ON m.uid = b.uid) q
	WHERE l.id = q.id AND NOT l.billed
	RETURNING l.id),
ghosts AS (
	SELECT b.uid FROM batch b
	WHERE NOT EXISTS (SELECT 1 FROM debited d WHERE d.uid = b.uid)
		AND NOT EXISTS (SELECT 1 FROM forced f WHERE f.uid = b.uid))
SELECT -1::bigint, -1::bigint,
	(SELECT COUNT(*) FROM batch)::bigint,
	(SELECT COUNT(*) FROM debited)::bigint,
	(SELECT COUNT(*) FROM forced)::bigint,
	(SELECT COUNT(*) FROM marked)::bigint,
	(SELECT COUNT(*) FROM ghosts)::bigint,
	NULL::bigint, NULL::text
UNION ALL
SELECT uid, balance_after, 0, 0, 0, 0, 0,
	CASE WHEN crossed THEN threshold END,
	CASE WHEN crossed THEN email END
FROM changed
ORDER BY 1`

// settleOrgSQL org 车道结算语句（spec 2026-12-12-org-shared-balance §7.2，P3，
// 形状逐字冻结）。与用户两车道同构（batch → totals → 扣减 → 标记），额外一个
// `budgeted` CTE（成员额度累加）与两个累加器（settled_cost_total / 应收）。
//
// A′ 部分覆盖 + 应收：
//
//	covered=LEAST(balance,delta)；balance-=covered；receivables+=delta-covered
//
// 同语句标记 ⇒ `receivables>0 ⇒ balance==0` 恒成立；零金额行不走本车道
// （cost>0 过滤 ⇒ 免费行不消耗额度）。
//
// ⚠ 四个**不可改**的实测结论（真库验证过，改一个就出资金 bug / 死锁）：
//  1. `covered` 的 FROM 必须 `wallet_totals t JOIN wallet_pre p ON p.org_id = t.oid`：
//     漏掉这个 JOIN 会让 p 变成未定义引用，PG 直接 42P01（org 车道每次结算必败）。
//  2. `wallet_pre` 必须 `FOR UPDATE`：不加锁时并发 credit 会让 EPQ 重评后
//     receivables 增 0 而 shortfall 仍 >0 ⇒ **假阳 settle_arrears 流水**
//     （实测 shortfall 150 假阳 vs 加锁 0）。
//  3. RETURNING 的 w.balance/w.receivables 是**更新后**值 ⇒ 短缺额必须用
//     `GREATEST(t.delta - p.old_balance, 0)`（wallet_pre 的读侧预取），
//     不能写 `t.delta > w.balance`（读新值会误判）。
//  4. `org_lock_anchor` 的**显式** `FOR KEY SHARE` 必须先于 `budgeted` 执行（原因写在
//     该 CTE 上方的**就地注释**里）：P3 锁序裁决（K7′）真库复现——只靠 `arrears_log`
//     的外键取 organizations 时，它由 AFTER ROW 触发器在**语句末尾**取得 ⇒ 实际锁序
//     变成 `usage_logs → org_members → org_wallets → organizations`，与 P1 替换写
//     （`organizations → org_members`）构成确定性 ABBA（`settle × ReplaceOrgMembers`
//     40P01，真函数自然并发 50/500）。删掉该 CTE 或去掉 `budgeted` 对它的依赖
//     = 死锁回归。
//
// ghosts（钱包行缺失，只可能是数据损坏）⇒ 标记 + 计数 + WARN，**绝不**回落成员
// 个人余额（那是把组织欠款静默转嫁给个人）。
//
// 终 SELECT：首行 oid=-1 聚合哨兵（ORDER BY 1 恒置首）承载六计数，其余行为
// covered 的 (oid, balance_after)——Balances.SetOrg 定向刷新预检新鲜度。
const settleOrgSQL = `WITH batch AS (
	SELECT id, payer_id AS oid, user_id AS uid, cost
	FROM usage_logs
	WHERE NOT billed AND ` + billableSQL + ` AND cost > 0 AND payer_kind = 'org'
		AND payer_id % $2 = $3
	ORDER BY id LIMIT $1),
totals AS (
	SELECT oid, uid, SUM(cost)::numeric AS delta FROM batch GROUP BY oid, uid),
wallet_totals AS (
	SELECT oid, SUM(delta) AS delta, COUNT(*) AS member_cnt FROM totals GROUP BY oid),
wallet_pre AS (
	SELECT w.org_id, w.balance AS old_balance, w.receivables AS old_receivables
	FROM org_wallets w
	WHERE w.org_id IN (SELECT oid FROM wallet_totals) FOR UPDATE),
-- K7′ 锁序锚（**名字即语义**：这不是查询条件，是 organizations 的 KEY SHARE 取锁点；
-- anchor = 把「所有 organizations 锁先于任何 org_members 写」钉进执行计划的那块 CTE）。
-- 为什么需要：K7′ 全序 org_wallets → organizations(KEY SHARE) → org_members；
-- 本 CTE 依赖 wallet_pre（保证钱包先行）且必须被 budgeted 依赖（保证成员最后）。
-- 删掉它 / 让 budgeted 不再依赖它 = org_lock_anchor 从计划消失（不再是 InitPlan）
-- → 锁序回退 [usage_logs, org_members, org_wallets, organizations]
-- → settle × ReplaceOrgMembers 确定性 40P01（真库 50/500 复现）。
-- **禁止改成真 JOIN**（budgeted … FROM totals JOIN org_lock_anchor）：锁序保证会从
-- 显式 InitPlan（One-Time Filter，计划里直接可读）降级为「MATERIALIZED CTE 首次被
-- 扫描时整体物化」这一执行器细节；多组织批下允许「取一个 org 的锁 → 改它的成员 →
-- 再取下一个 org 的锁」的交错，而现有确定性门只覆盖单组织，抓不到这种退化。
org_lock_anchor AS MATERIALIZED (
	SELECT o.id FROM public.organizations o
	WHERE o.id IN (SELECT org_id FROM wallet_pre) FOR KEY SHARE),
covered AS (
	UPDATE org_wallets w
	SET balance = w.balance - LEAST(w.balance, t.delta),
	    receivables = w.receivables + GREATEST(t.delta - w.balance, 0),
	    settled_cost_total = w.settled_cost_total + t.delta,
	    updated_at = now()
	FROM wallet_totals t JOIN wallet_pre p ON p.org_id = t.oid
	WHERE w.org_id = t.oid
	RETURNING w.org_id AS oid, w.balance AS balance_after,
		w.receivables AS receivables_after, t.delta,
		GREATEST(t.delta - p.old_balance, 0) AS shortfall),
budgeted AS (
	UPDATE org_members m SET spend_used_millis = m.spend_used_millis + t.delta,
		updated_at = now()
	FROM totals t
	WHERE m.org_id = t.oid AND m.user_id = t.uid AND m.spend_limit_millis > 0
		-- K7′ 锁序依赖（**恒真谓词，不改行集**）：只为造 budgeted → org_lock_anchor
		-- 的依赖边，让 org_members 的写永远排在 organizations 取锁之后。删掉本行
		-- = 上一段注释的 40P01 死锁回归（org_lock_anchor 从计划消失）。
		AND (SELECT COUNT(*) FROM org_lock_anchor) >= 0
	RETURNING m.org_id, m.user_id),
arrears_log AS (
	INSERT INTO org_balance_logs
		(org_id, kind, amount, balance_after, receivables_after, covered, last_usage_id)
	SELECT c.oid, 'settle_arrears', c.shortfall, c.balance_after, c.receivables_after,
		c.delta - c.shortfall, b.last_id
	FROM covered c
	JOIN (SELECT oid, MAX(id) AS last_id FROM batch GROUP BY oid) b ON b.oid = c.oid
	WHERE c.shortfall > 0
	RETURNING org_id),
marked AS (
	UPDATE usage_logs l SET billed = TRUE FROM batch b
	WHERE l.id = b.id AND NOT l.billed
	RETURNING l.id),
ghosts AS (
	SELECT b.oid FROM batch b
	WHERE NOT EXISTS (SELECT 1 FROM covered c WHERE c.oid = b.oid))
SELECT -1::bigint, -1::bigint,
	(SELECT COUNT(*) FROM batch)::bigint,
	(SELECT COUNT(*) FROM marked)::bigint,
	(SELECT COUNT(*) FROM budgeted)::bigint,
	(SELECT COUNT(*) FROM arrears_log)::bigint,
	(SELECT COUNT(*) FROM ghosts)::bigint
UNION ALL
SELECT oid, balance_after, 0, 0, 0, 0, 0 FROM covered
ORDER BY 1`

// settleFefoSQL Temp 车道集合化 FEFO 结算语句：FEFO 序（expires ASC NULLS
// LAST）、行级条件扣（amount>=take）、部分覆盖三语义经 rn/cum 窗口函数集合化
// 保持；cum 显式 ROWS 帧——默认 RANGE 帧在 expires_at 并列时会给并列行相同
// cum，边界部分扣公式失真（少扣差额误入余额），ROWS 帧逐行累加消除并列歧义。
// spill>0 用户进余额条件扣→透支补刀→幽灵隔离，链形与 Balance 车道同构；
// Σdrawn 一致性结构性成立（spill 由实际 drawn 推导，条件扣丢行自动并入 spill）。
// batch 谓词与 Balance 车道逐字同谱系：payer_kind IS NULL 正面白名单（见上）。
const settleFefoSQL = `WITH batch AS (
	SELECT id, COALESCE(user_id, 0) AS uid, cost
	FROM usage_logs
	WHERE NOT billed AND ` + billableSQL + ` AND cost > 0
		AND payer_kind IS NULL
		AND COALESCE(user_id, 0) % $2 = $3
		AND COALESCE(user_id, 0) IN (
			SELECT user_id FROM temp_balances
			WHERE amount > 0 AND (expires_at IS NULL OR expires_at > now()))
	ORDER BY id LIMIT $1),
totals AS (SELECT uid, SUM(cost)::numeric AS delta FROM batch GROUP BY uid),
temp_pool AS (
	SELECT t.id AS tid, t.user_id AS uid, t.amount,
		ROW_NUMBER() OVER (PARTITION BY t.user_id ORDER BY t.expires_at NULLS LAST) AS rn,
		SUM(t.amount) OVER (PARTITION BY t.user_id ORDER BY t.expires_at NULLS LAST
			ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS cum
	FROM temp_balances t
	WHERE t.user_id IN (SELECT uid FROM totals) AND t.amount > 0
		AND (t.expires_at IS NULL OR t.expires_at > now())),
takes AS (
	SELECT p.tid, p.uid,
		CASE WHEN p.cum <= t.delta THEN p.amount
			ELSE t.delta - (p.cum - p.amount) END AS take
	FROM temp_pool p JOIN totals t ON t.uid = p.uid
	WHERE p.cum - p.amount < t.delta),
temp_drawn AS (
	UPDATE temp_balances tt SET amount = tt.amount - x.take
	FROM takes x WHERE tt.id = x.tid AND tt.amount >= x.take
	RETURNING x.uid AS uid, x.take),
spill AS (
	SELECT t.uid, t.delta - COALESCE(SUM(d.take), 0) AS spill
	FROM totals t LEFT JOIN temp_drawn d ON d.uid = t.uid
	GROUP BY t.uid, t.delta
	HAVING t.delta - COALESCE(SUM(d.take), 0) > 0),
debited AS (
	UPDATE users u SET balance = u.balance - s.spill
	FROM spill s WHERE u.id = s.uid AND u.balance >= s.spill
	RETURNING u.id AS uid, u.balance AS balance_after, s.spill AS delta,
		u.balance_warning_threshold AS threshold, u.email),
forced AS (
	UPDATE users u SET balance = u.balance - s.spill
	FROM spill s WHERE u.id = s.uid AND u.id NOT IN (SELECT uid FROM debited)
	RETURNING u.id AS uid, u.balance AS balance_after, s.spill AS delta,
		u.balance_warning_threshold AS threshold, u.email),
changed AS (
	SELECT settled.*,
		threshold > 0 AND balance_after + delta > threshold
			AND balance_after <= threshold AS crossed
	FROM (
		SELECT uid, balance_after, delta, threshold, email FROM debited
		UNION ALL
		SELECT uid, balance_after, delta, threshold, email FROM forced) settled),
od_map AS (
	SELECT uid, TRUE AS od FROM forced
	UNION ALL
	SELECT uid, FALSE AS od FROM debited),
marked AS (
	UPDATE usage_logs l SET billed = TRUE,
		overdraft = COALESCE(q.od, FALSE)
	FROM (
		SELECT b.id, b.uid, m.od
		FROM batch b LEFT JOIN od_map m ON m.uid = b.uid) q
	WHERE l.id = q.id AND NOT l.billed
	RETURNING l.id),
ghosts AS (
	SELECT b.uid FROM batch b JOIN spill s ON s.uid = b.uid
	WHERE NOT EXISTS (SELECT 1 FROM debited d WHERE d.uid = b.uid)
		AND NOT EXISTS (SELECT 1 FROM forced f WHERE f.uid = b.uid))
SELECT -1::bigint, -1::bigint,
	(SELECT COUNT(*) FROM batch)::bigint,
	(SELECT COUNT(*) FROM debited)::bigint,
	(SELECT COUNT(*) FROM forced)::bigint,
	(SELECT COUNT(*) FROM marked)::bigint,
	(SELECT COUNT(*) FROM ghosts)::bigint,
	NULL::bigint, NULL::text
UNION ALL
SELECT uid, balance_after, 0, 0, 0, 0, 0,
	CASE WHEN crossed THEN threshold END,
	CASE WHEN crossed THEN email END
FROM changed
ORDER BY 1`
