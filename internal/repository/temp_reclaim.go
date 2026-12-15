// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"database/sql"
	"fmt"
)

// temp_reclaim.go 孤儿授信回收（spec temp-grant-reclaim 切片 C，语义来源 = 设计
// subscription-plans §7.4）：把「已过期且正额」的 `temp_balances` 行置 0。
//
// 目的**不是产品语义**（到期作废由 FEFO 谓词的 `expires_at > now()` 保证——过期行
// 本来就不可花），而是**性能保险**：0022 的部分索引
// `tempbalance_active_grant` 的谓词只有 `amount > 0`（`now()` 不是 immutable），
// 过期正额行仍在索引里、不提供选择性 ⇒ 只有把它们零化，索引规模才 ∝ 在用授信行。
//
// 与 `activeGrantPredicate`（temp_balance_sql.go）是**互补关系**（不是第二份判据）：
//   - 可花/结算取批：`amount > 0 AND (expires_at IS NULL OR expires_at > now())`
//   - 回收：          `amount > 0 AND expires_at IS NOT NULL AND expires_at < now()`
//
// 边界 `expires_at == now()` 两边都不含（严格 `>` 与严格 `<`）：下一 tick 才回收，
// 不泄漏。**并发口径是诚实的**（别写「行集天然不相交」）：两条语句各用自己的事务
// `now()`，所以 `expires_at ∈ (T_FEFO, T_reclaim]` 的行可被 FEFO 与回收**同时看到**；
// 若回收先提交把该行 `amount = 0`，FEFO 的条件扣
// （`billing_settle_sql.go` 的 `WHERE tt.amount >= x.take`）不命中 ⇒ 这笔 take 掉出
// `temp_drawn` ⇒ `spill` 扣 `users.balance`（可能透支）——与设计 §11「吊销瞬间」同一
// 个机制，不产生错账。完整口径与残余风险见 internal/billing/AGENTS.md 的「孤儿授信
// 回收」节。
//
// 纪律（改这条 SQL 前先读 internal/billing/AGENTS.md 的「孤儿授信回收」节）：
//   - **只置 0，不删行**（`amount = 0`；`COUNT(*)` 不变）；不碰 `amount <= 0`（负额
//     是扣减记录，不倒扣）、不碰 `expires_at IS NULL`（永久）、不碰未过期行；
//   - `ORDER BY expires_at` 升序（最老的先回收）+ `LIMIT $1` + `FOR UPDATE SKIP
//     LOCKED`：每批有界、并发回收器取不相交批次、不锁 FEFO 的在用行；
//   - 设计字面 `LIMIT 5000` → 本实现 `LIMIT $1`（调用方常量 5000）是有意偏离：
//     同一语义、上限参数化（测试与计划实测要注入更小的批）；
//   - 调用方**循环到返回 0**（不是 join 行数——见设计 §7.4）。
//
// ⚠ **切片 D 义务（前瞻门兜底）**：`subscription_cycles` 在切片 D 的
// `0023_subscription_core` 才建（设计 §6.1/§7.3）。D 之前不存在 cycle 行，排除恒真，
// 回收所有过期正额行 = 正确行为。**切片 D 引入 `subscription_cycles` 的同一次改动
// 必须把下面这行补进本 SQL**（收口要读剩余额做 `unused_amount` 报表快照，回收不得
// 抢跑；设计 §7.4 + F5）：
//
//	AND NOT EXISTS (SELECT 1 FROM subscription_cycles c
//	                 WHERE c.grant_temp_balance_id = t.id AND c.settled_at IS NULL)
//
// 前瞻门 `TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists`
// （temp_reclaim_pg_test.go）：`to_regclass('public.subscription_cycles')` 为 NULL
// ⇒ skip 并写明理由；表存在 ⇒ 按**最终 SQL 值**断言同时含 `NOT EXISTS` /
// `subscription_cycles` / `settled_at IS NULL`（D 把排除拆成 const 拼接也不会误红）。
//
// 本 SQL 是**唯一文本**：worker/测试/脚本都不得复制（测试引用本 const 或调方法）。
const reclaimExpiredTempBalancesSQL = `WITH gone AS (
	SELECT t.id FROM temp_balances t
	 WHERE t.amount > 0 AND t.expires_at IS NOT NULL AND t.expires_at < now()
	 ORDER BY t.expires_at
	 LIMIT $1 FOR UPDATE SKIP LOCKED)
UPDATE temp_balances t SET amount = 0 FROM gone WHERE t.id = gone.id`

// ReclaimExpiredTempBalances 一批孤儿授信回收（返回被置 0 的行数；0 = 已收敛）。
//
// batchLimit <= 0 直接报错（**不静默默认**：静默退化成一个隐式常量会让调用方以为
// 自己配置的批上限生效了）；调用方（billing.TempReclaimWorker）以自己的常量/配置
// 传入上限。返回 `RowsAffected()`（= `UPDATE n` 标签 = 真正被更新的行数）。
//
// 错误只包 `reclaim expired temp balances: %w`——**不含 SQL 文本/SQLSTATE/参数**
// （日志与 /ops 的 `last_error` 直接消费它；SQL 文本会泄漏实现细节且刷屏）。
func (r *Repository) ReclaimExpiredTempBalances(ctx context.Context, batchLimit int) (int64, error) {
	if batchLimit <= 0 {
		return 0, fmt.Errorf("reclaim expired temp balances: batch limit must be positive (got %d)", batchLimit)
	}
	var res sql.Result
	if err := r.driver.Exec(ctx, reclaimExpiredTempBalancesSQL, []any{batchLimit}, &res); err != nil {
		return 0, fmt.Errorf("reclaim expired temp balances: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("reclaim expired temp balances: rows affected: %w", err)
	}
	return n, nil
}
