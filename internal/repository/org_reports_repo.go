// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

// org_reports_repo.go 组织**对账**的持久面（spec 2026-12-12-org-shared-balance
// §7.3 / §9.2 / §12-P5，P5）：钱包行 + 资金流水按 kind 的 I/O/WO 三面聚合，
// **一条语句**。
//
// # 两条硬约束（来自 spec，不是风格）
//
//  1. **对账不读明细日志**：`usage_logs` 是日分区表，30 天前的分区会被 retention
//     DROP ⇒ Σusage_logs.cost 对不上是结构性的。对账只消费钱包行的封账累加器
//     `settled_cost_total` 与资金流水的三面求和（`kind` 词表取自 domain 常量）。
//  2. **报表只读**：本文件的语句全是 SELECT（无事务、无 UPDATE org 表）——
//     不参与 K7′ 锁序，也绝不与结算/转账抢行锁。
//
// P5 r2 起**用量报表也不在本文件**：组织/分组/模型/key 的用量一律读聚合桶
// （`stat_org_query_repo.go`，K15）。r1 的 `orgUsageDailySQL`（对 usage_logs 现聚合）
// 已随 owner 裁决整体删除。
//
// 查询级超时：报表窗口可跨多天，单条慢查询会长期占用池连接。全仓**不设**会话级
// `statement_timeout`（与 admin 面 ScanStats 大窗口聚合实测冲突，见 repository.go
// 的池超时注释），因此报表在**每条查询**上自己加 `context.WithTimeout`
// （与 billing 的 settleTimeout 同一形态：查询级 deadline，不是全局开关）。

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// orgReportQueryTimeout 单条报表查询的 deadline（查询级，不用全局 statement_timeout）。
//
// 聚合桶读面的实测是毫秒级；5s 是「极端并发/冷缓存下也不该超过」的上界，超时即取消
// 查询并让端点 500（不静默返回半份报表——空 Daily 会被前端读成「没有用量」）。
// 用量桶查询（stat_org_query_repo.go）共用本常量。
const orgReportQueryTimeout = 5 * time.Second

// by-group **默认读面**的行数上界（F2，有界读面）不再有本文件的私有常量：唯一事实源是
// `domain.OrgMaxGroups`（= `PUT group-assignments` 的结构性上限 100）——service 的写面
// 校验与这里的防御性 LIMIT 引用同一常量（曾经双份：orgMaxGroups /
// orgReportMaxGroupRows；门禁 TestOrgMaxGroupsSingleSource 钉住只此一处）。
//
// 窗口内按组聚合最多 100 行——裁决实测的「天 × 组全交叉」在 180d/100 组时是 18,000 行 /
// 2.3MB，默认读面不得再出现那种形态。防御性 LIMIT 兜住「窗口内多次替换授予导致历史
// group_id 累积 >100」的边角：报表是运营视图，按 group_id 升序截断、行为确定（回执带
// truncated/total_groups，不静默）。

// orgReconciliationSQL 对账事实的唯一语句（钱包行 LEFT JOIN 资金流水，按 kind 分组）。
//
// 用 GROUP BY kind 而不是三条 `SUM(...) FILTER (WHERE kind IN …)`：kind 词表的
// **唯一来源**是 domain 常量，三面归属在 Go 侧按同一份常量判定（
// orgBalanceKindFace）——SQL 里再抄一遍 IN 列表就是第二份词表。
//
// LEFT JOIN 保证「零流水」的组织仍出一行（kind NULL、amount NULL）：钱包行恒存在，
// 无流水是合法初始态，不是缺行。
const orgReconciliationSQL = `SELECT w.balance, w.receivables, w.settled_cost_total,
        l.kind, COALESCE(SUM(l.amount), 0)::bigint
   FROM public.org_wallets w
   LEFT JOIN public.org_balance_logs l ON l.org_id = w.org_id
  WHERE w.org_id = $1
  GROUP BY w.balance, w.receivables, w.settled_cost_total, l.kind
  ORDER BY l.kind NULLS FIRST`

// orgBalanceKindFace 资金流水 kind → 对账三面（I / O / WO）的唯一 Go 侧判定。
//
// 不在三面里的 kind（`settle_arrears` / `budget_reset` / 未来新增）返回 0：恒等式的
// 三面只认「独立增减资金」的流水，应收的形成与成员额度审计都不是。
func orgBalanceKindFace(kind string) int {
	switch {
	case slices.Contains(domain.OrgFundsInflowKinds, kind):
		return 1
	case slices.Contains(domain.OrgFundsOutflowKinds, kind):
		return 2
	case kind == domain.OrgBalanceKindWriteOff:
		return 3
	}
	return 0
}

// GetOrgWalletFacts 对账事实（R4）：钱包三值 + 资金流水 I/O/WO 三面求和。组织钱包
// 行缺失 → ErrNotFound（钱包行恒存在：迁移回填 + 建组织同事务插入 ⇒ 缺失 = 数据损坏）。
func (r *OrgRepo) GetOrgWalletFacts(ctx context.Context, orgID int64) (*domain.OrgWalletFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, orgReportQueryTimeout)
	defer cancel()
	rows, err := r.query(ctx, orgReconciliationSQL, []any{orgID})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &domain.OrgWalletFacts{}
	found := false
	for rows.Next() {
		var (
			balance, receivables, settled int64
			kind                          sql.NullString
			amount                        int64
		)
		if err := rows.Scan(&balance, &receivables, &settled, &kind, &amount); err != nil {
			return nil, err
		}
		found = true
		out.Balance, out.Receivables, out.SettledCostTotal = balance, receivables, settled
		if !kind.Valid {
			continue // 零流水组织：LEFT JOIN 的空行
		}
		switch orgBalanceKindFace(kind.String) {
		case 1:
			out.Credits += amount
		case 2:
			out.Debits += amount
		case 3:
			out.WriteOffs += amount
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: org wallet id=%d", ErrNotFound, orgID)
	}
	return out, nil
}

// --- Repository 门面委托（service 的 Store 复合面） ---

// GetOrgWalletFacts 见 OrgRepo.GetOrgWalletFacts。
func (r *Repository) GetOrgWalletFacts(ctx context.Context, orgID int64) (*domain.OrgWalletFacts, error) {
	return r.Orgs.GetOrgWalletFacts(ctx, orgID)
}
