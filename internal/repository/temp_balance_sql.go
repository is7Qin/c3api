// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// temp_balance_sql.go 「该 user_id 在 temp_balances 有未过期正额授信」判据的**唯一
// 文本**（spec wallet-spendable-followups §4.1）。三条消费方必须认同一批行，否则
// 会出现「预检说有钱、结算说不算授信」的静默错判：
//   - 钱包装载：`loadWalletsSQL`（本文件）→ `UserRepo.LoadWallets` → billing 可花快照；
//   - 结算 balance 车道：`settleBalanceSQL` 的 `NOT IN` 子查询（billing_settle_sql.go）；
//   - 结算 FEFO 车道：`settleFefoSQL` 的 `IN` 子查询与 `temp_pool` CTE（同上）。
//
// **改这个 const = 同时改请求期可花与结算取批判据**。它不带表别名（`loadWalletsSQL`
// 内层聚合与 FEFO `temp_pool` 共用；两处作用域只有 temp_balances 一列同名，无歧义）。
// 结构性门 `TestActiveGrantPredicateSingleSource` 钉住「包内非测试源码的字符串字面量
// 只有这一份、且四条 SQL 都拼了它」（`now()` 非 immutable，所以过期判定只能在查询
// 侧——0022 的部分索引谓词只含 `amount > 0`）。
const activeGrantPredicate = "amount > 0 AND (expires_at IS NULL OR expires_at > now())"

// loadWalletsSQL 全量钱包快照（users.balance + 未过期正额授信合计）的唯一 SQL
// （spec wallet-spendable §4 冻结形状；提取成包级 const 是为了让同包测试能直接
// EXPLAIN 生产文本，`UserRepo.LoadWallets` 函数体里不再有字面量 SQL）。形状要点
// （LEFT JOIN / COALESCE / `::bigint` / 行集不变量）见 `LoadWallets` 的方法注释。
const loadWalletsSQL = `SELECT u.id, u.balance, COALESCE(c.credit, 0)::bigint
FROM users u
LEFT JOIN (
	SELECT user_id, SUM(amount) AS credit
	FROM temp_balances
	WHERE ` + activeGrantPredicate + `
	GROUP BY user_id) c ON c.user_id = u.id`
