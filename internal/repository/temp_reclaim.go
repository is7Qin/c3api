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
//   - **不碰被「未收口周期」认领的行**（`subscription_cycles.grant_temp_balance_id`
//     指向它且 `settled_at IS NULL`）：收口（`closeCycle`，D2）要读该周期授信的剩余额
//     写 `unused_amount` 报表快照，回收抢跑先零化会让快照恒 0（设计 §7.4 / F5）；
//   - `ORDER BY expires_at` 升序（最老的先回收）+ `LIMIT $1` + `FOR UPDATE SKIP
//     LOCKED`：每批有界、并发回收器取不相交批次、不锁 FEFO 的在用行；
//   - 设计字面 `LIMIT 5000` → 本实现 `LIMIT $1`（调用方常量 5000）是有意偏离：
//     同一语义、上限参数化（测试与计划实测要注入更小的批）；
//   - 调用方**循环到返回 0**（不是 join 行数——见设计 §7.4）。
//
// **未收口周期排除（已由 0023 + 本改动落地）**：`subscription_cycles` 由迁移
// `0023_subscription_core` 建（设计 §6.1/§7.3），head<23 的库上本二进制走启动门的
// ModeReadonly（`RequiredVersion=23`）⇒ 本 SQL 引用它是安全的（与 D2 的 raw SQL 面
// 同一条水位保证）。排除条件是下面这句（**保持同一行字面**——前瞻门按字面子串断言）：
//
//	AND NOT EXISTS (SELECT 1 FROM subscription_cycles c WHERE c.grant_temp_balance_id = t.id AND c.settled_at IS NULL)
//
// 语义：一个未收口周期（`settled_at IS NULL`）通过 `grant_temp_balance_id` 认领的授信
// 行**不由回收器零化**——收口要读剩余额写 `unused_amount` 报表快照（设计 §7.4 / F5），
// 回收抢跑会让快照恒 0。`closeCycle` 与 `unused_amount` 本身仍由切片 D2 实现。
//
// 两个门钉住它：
//   - 前瞻门 `TestPGReclaimSQLExcludesOpenCyclesOnceCyclesTableExists`
//     （temp_reclaim_pg_test.go）：表不存在 ⇒ skip；存在 ⇒ 按**最终 SQL 值**断言同时含
//     `NOT EXISTS` / `subscription_cycles` / `settled_at IS NULL`（0023 落地后已转 PASS）；
//   - 行为门 `TestPGReclaimSkipsOpenCycles`：被未收口 cycle 认领的过期正额行不回收、
//     无 cycle 的行回收、`RowsAffected` 只计被回收的行、收口后再回收该行被置 0。
//
// 本 SQL 是**唯一文本**：worker/测试/脚本都不得复制（测试引用本 const 或调方法）。
const reclaimCandidatePredicate = `t.amount > 0 AND t.expires_at IS NOT NULL AND t.expires_at < now()
	 AND NOT EXISTS (SELECT 1 FROM subscription_cycles c WHERE c.grant_temp_balance_id = t.id AND c.settled_at IS NULL)`

// reclaimExpiredTempBalancesSQL 回收语句（回收谓词是上面那条**单源**常量）。
const reclaimExpiredTempBalancesSQL = `WITH gone AS (
	SELECT t.id FROM temp_balances t
	 WHERE ` + reclaimCandidatePredicate + `
	 ORDER BY t.expires_at
	 LIMIT $1 FOR UPDATE SKIP LOCKED)
UPDATE temp_balances t SET amount = 0 FROM gone WHERE t.id = gone.id`

// reclaimBacklogRowsSQL `/ops` 的积压行数（spec subscription-sweep §1.8）：**同一个**
// 回收谓词的只读计数。
//
// 为什么必须复用谓词而不是另写一份 `count(*)`：积压值的作用是回答「回收器还欠多少」
// ——若计数谓词与回收谓词分叉（例如漏掉 `NOT EXISTS(未收口周期)`），面板会长期显示
// 不为 0 的积压而回收器其实已经无事可做，运维会被引向修一个不存在的故障。
const reclaimBacklogRowsSQL = `SELECT count(*) FROM temp_balances t
	 WHERE ` + reclaimCandidatePredicate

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

// ReclaimBacklogRows 孤儿授信回收的积压行数（只读计数，`/ops` 的
// `reclaim_backlog_rows`）。谓词与回收语句共用 `reclaimCandidatePredicate`（单源）。
//
// 口径：回收器**此刻**要处理的过期正额行数（不含被未收口周期认领的行——那些行必须
// 留给 `closeCycle` 读剩余额写 `unused_amount`）。>0 只说明「还没回收」，不是错误。
func (r *Repository) ReclaimBacklogRows(ctx context.Context) (int64, error) {
	rows, err := r.subQuery(ctx, reclaimBacklogRowsSQL)
	if err != nil {
		return 0, fmt.Errorf("reclaim backlog rows: %w", err)
	}
	return scanSingleCount(rows, "reclaim backlog rows")
}
