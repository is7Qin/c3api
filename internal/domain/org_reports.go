// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"errors"
	"time"
)

// 组织**报表**（spec 2026-12-12-org-shared-balance §7.3 / §9.2 / §12-P5，P5）的值类型与
// 唯一纯函数：对账恒等式（R4）+ 组织用量报表（读聚合桶）。
//
// 与 org_funds.go 的分工：那边是资金事实（钱包/流水/额度），本文件只承载**只读派生**。
// 对账是**恒等式**而不是「再实现一遍结算」：它只消费钱包行的封账累加器
// `settled_cost_total` 与资金流水按 kind 的三面聚合，**绝不**读 `usage_logs`
// （30d 日分区会被 DROP ⇒ Σcost 对不上是结构性的，不是数据问题）。
//
// **用量报表只读聚合桶**（K15）：组织总量与「组织×模型」读 `usage_entity_stats`
// 的 `entity_type='org'` 桶（小时桶，读时按 UTC 日求和）；「组织×分组」读
// `usage_org_group_hourly`（小时桶，读时按 UTC 日求和，K16-③）。统计面的任何查询都不得触达 `usage_logs`
// ——实测单组织独占 300 万行时现聚合走 parallel Seq Scan ×30，0.88–1.08s/请求。
//
// 金额单位一律单位（int64）；kind 词表**只**取自 org_funds.go 的常量
// （`OrgFundsInflowKinds` / `OrgFundsOutflowKinds` / `OrgBalanceKindWriteOff`）——
// `org_balance_logs.kind` 是形状 CHECK 不是值域枚举，拼写错误 DB 不拦。

// OrgWalletFacts 对账聚合的**原始事实**（仓储单条查询的结果，无派生量）。
//
// Balance/Receivables/SettledCostTotal 直接来自 `org_wallets` 的当前行；
// Credits/Debits/WriteOffs 是 `org_balance_logs` 按 kind 词表的三面求和（只取
// I/O/WO 三面，`settle_arrears` 与 `budget_reset` **不进**恒等式——前者是应收的
// 形成过程、后者是成员额度审计，两者都不是对资金的独立增减）。
type OrgWalletFacts struct {
	Balance          int64
	Receivables      int64
	SettledCostTotal int64
	Credits          int64 // I = Σ(kind ∈ inflow)
	Debits           int64 // O = Σ(kind ∈ outflow)
	WriteOffs        int64 // WO = Σ(kind = write_off)
}

// OrgReconciliation 对账报表（GET …/reconciliation 的搬运值；R4 恒等式）。
//
// 恒等式（spec §7.3 冻结，r1 的 Σcredits − Σdebits − (W+R) == Σusage 符号错已更正）：
//
//	expected = I − O − balance + R + WO
//	delta    = settled_cost_total − expected
//	ok       = delta == 0
//
// 直观解释：组织钱包的封账累计支出 = 入金 − 出金 − 剩余余额 + 应收 + 核销。任何
// 「余额/应收被绕过资金流水直接改动」「流水 kind 写错面」都会让 delta != 0。
type OrgReconciliation struct {
	Credits          int64
	Debits           int64
	WriteOffs        int64
	Balance          int64
	Receivables      int64
	SettledCostTotal int64
	Expected         int64
	Delta            int64
	OK               bool
}

// ReconcileOrgWallet 对账恒等式的**唯一实现**（纯函数；service 与报表端点共用）。
func ReconcileOrgWallet(f OrgWalletFacts) OrgReconciliation {
	expected := f.Credits - f.Debits - f.Balance + f.Receivables + f.WriteOffs
	delta := f.SettledCostTotal - expected
	return OrgReconciliation{
		Credits:          f.Credits,
		Debits:           f.Debits,
		WriteOffs:        f.WriteOffs,
		Balance:          f.Balance,
		Receivables:      f.Receivables,
		SettledCostTotal: f.SettledCostTotal,
		Expected:         expected,
		Delta:            delta,
		OK:               delta == 0,
	}
}

// OrgUsageMeasures 用量测量列（日行 / 模型行 / 分组行共用同一组列，纯值语义）。
type OrgUsageMeasures struct {
	Requests     int64
	Errors       int64
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Cost         int64 // 单位
}

var errUsageOverflow = errors.New("usage report: measure overflow")

// Add 逐项累加，全部可表示才更新。AddChecked 的原始错误含操作数，不透传。
func (m *OrgUsageMeasures) Add(o OrgUsageMeasures) error {
	var next OrgUsageMeasures
	var err error
	if next.Requests, err = AddChecked(m.Requests, o.Requests); err != nil {
		return errUsageOverflow
	}
	if next.Errors, err = AddChecked(m.Errors, o.Errors); err != nil {
		return errUsageOverflow
	}
	if next.InputTokens, err = AddChecked(m.InputTokens, o.InputTokens); err != nil {
		return errUsageOverflow
	}
	if next.OutputTokens, err = AddChecked(m.OutputTokens, o.OutputTokens); err != nil {
		return errUsageOverflow
	}
	if next.TotalTokens, err = AddChecked(m.TotalTokens, o.TotalTokens); err != nil {
		return errUsageOverflow
	}
	if next.Cost, err = AddChecked(m.Cost, o.Cost); err != nil {
		return errUsageOverflow
	}
	*m = next
	return nil
}

// OrgUsageDay 组织用量报表的一行（按 **UTC 日历日**聚合）。Day 是 UTC 日历日
// （`bucket_time AT TIME ZONE 'UTC'` 的日期，与库会话时区无关）。
type OrgUsageDay struct {
	Day time.Time
	OrgUsageMeasures
}

// OrgUsageModel 组织用量「按模型」的窗口汇总行（`usage_entity_stats` 的 model
// 维度；桶维度 = org × model，K16 允许的两维）。
type OrgUsageModel struct {
	Model string
	OrgUsageMeasures
}

// OrgUsageGroup 组织用量「按分组」的窗口汇总行（`usage_org_group_hourly` 的
// group 维度折成窗口；桶维度 = org × group，K16）。
type OrgUsageGroup struct {
	GroupID int64
	OrgUsageMeasures
}

// OrgUsageGroupDay 组织×分组×UTC 日的一行（`usage_org_group_hourly` 的直读行）。
type OrgUsageGroupDay struct {
	Day     time.Time
	GroupID int64
	OrgUsageMeasures
}

// OrgUsageReport 组织用量报表（GET …/usage 的搬运值）：
//
//   - Daily = 按 UTC 日历日汇总（小时桶读时折日；无用量的日子不出现）；
//   - Models = 按模型分组的窗口汇总（`model` 过滤非空时只剩该模型）；
//   - Groups = 按分组分组的窗口汇总（仅 owner 面 / by-group 读取时填充；nil =
//     未请求，不是「没有分组用量」——两者由 len 区分，空切片 = 真的没有）；
//   - GroupsTotal / GroupsTruncated = 分组读面的**窗口内分组总数**与「列表是否被
//     `domain.OrgMaxGroups`（=100） 截断」。截断必须显式（D4：静默少列 = 报表少算不可见）。
//
// 窗口是 [From, To) 半开区间（To = 请求时刻）；窗口上限由 service 按运行时
// `usage.stats_retention_days` 校验（K17，超限 400 并回带 max_days）。
type OrgUsageReport struct {
	Days  int
	From  time.Time
	To    time.Time
	Model string // 非空 = 只统计该模型（与查询参数回显一致）
	OrgUsageMeasures
	Daily           []OrgUsageDay
	Models          []OrgUsageModel
	Groups          []OrgUsageGroup
	GroupsTotal     int64 // 窗口内分组总数（LIMIT 之前；0 = 无分组用量）
	GroupsTruncated bool  // true = Groups 只含前 domain.OrgMaxGroups 个分组（显式截断）
}

// OrgUsageGroupWindow 组织×分组读面的**窗口总量**（LIMIT **之前**的精确事实）。
//
// 为什么单独成类型：默认读面按 `group_id` 升序 `LIMIT 100`，若把「截断后的各行相加」
// 当窗口总额，窗口内历史分组累积 >100 时总额会**静默偏小**（用户看到的「分组用量
// 合计」对不上组织总量）。仓储用窗口函数 `SUM(SUM(x)) OVER ()` 在 **LIMIT 之前**
// 求 6 个测量列的总和 + `count(*) OVER ()` 求分组总数 ⇒ 一次查询、一趟扫描、总额精确。
type OrgUsageGroupWindow struct {
	OrgUsageMeasures
	TotalGroups int64 // 窗口内分组数（LIMIT 之前）
}

// OrgUsageGroupReport 组织×分组用量的管理面报表（GET …/usage/by-group）——
// **有界读面（F2）**，两种模式互斥：
//
//   - 默认（GroupID == 0）：`Groups` = 窗口内**按组聚合**（≤100 行；结构性上限来自
//     `PUT group-assignments`，service 的 orgMaxGroups），`Daily` 恒空——**不得**返回
//     「天 × 组」全交叉（裁决实测 180d/100 组 = 18,000 行 / 2.3MB）；
//   - `?group_id=X`（GroupID == X > 0）：`Daily` = 该组的逐日序列（行数 ≤ 窗口覆盖的
//     UTC 日数），`Groups` = 该组**一行**窗口汇总（由同一份日行折叠，非第二条 SQL）。
//
// 窗口汇总恒为**精确值**（`OrgUsageGroupWindow`：LIMIT 前的全部组之和），
// `TotalGroups` = 窗口内分组总数、`Truncated = TotalGroups > len(Groups)`（显式截断）。
// 窗口上限与 K17 口径同 org usage（service 校验；超限 400 + max_days）。
type OrgUsageGroupReport struct {
	Days int
	From time.Time
	To   time.Time
	// GroupID 生效的分组过滤（0 = 默认按组聚合模式，未请求按天序列）。
	GroupID int64
	OrgUsageMeasures
	Daily       []OrgUsageGroupDay
	Groups      []OrgUsageGroup
	TotalGroups int64 // 窗口内分组总数（LIMIT 之前）
	Truncated   bool  // true = Groups 被 LIMIT 截断（显式；响应绝不静默少算）
}

// SummarizeOrgUsage 把逐日行折成窗口汇总（纯函数；日行由仓储按日升序给出，
// 服务层不另跑一条汇总 SQL——一份事实，避免逐日与汇总来自两次快照）。
func SummarizeOrgUsage(days []OrgUsageDay) (OrgUsageMeasures, error) {
	var out OrgUsageMeasures
	for _, d := range days {
		if err := out.Add(d.OrgUsageMeasures); err != nil {
			return OrgUsageMeasures{}, err
		}
	}
	return out, nil
}

// UserKeyUsageDay 用户「自己的 key」用量的逐日一行（`entity_type='key'` 桶
// 读时折日；key 集合来自当前用户名下的 key，绝不跨越他人）。
type UserKeyUsageDay struct {
	Day time.Time
	OrgUsageMeasures
}

// UserKeyUsage 用户「自己的 key」用量的按 key 窗口汇总一行。Name 由服务层按
// key 元数据补齐（桶里只有 key id）；桶无该 key 的行时零值。
type UserKeyUsage struct {
	KeyID int64
	Name  string
	OrgUsageMeasures
}

// UserKeyUsageReport GET /api/user/stats/keys 的搬运值（用户只看自己的 key）：
// Daily = 全部 key 合计的逐日；Keys = 逐 key 汇总（按成本降序，服务层排序）。
//
// KeysTotal / KeysTruncated = 该用户名下 key 总数与「列表是否被
// `MaxStatsListLimit`（200）截断」。>200 key 时报表与逐 key 汇总会少算尾部 ⇒ 必须
// 显式回执（D4：禁止静默截断）。
type UserKeyUsageReport struct {
	Days  int
	From  time.Time
	To    time.Time
	Model string
	OrgUsageMeasures
	Daily         []UserKeyUsageDay
	Keys          []UserKeyUsage
	KeysTotal     int64 // 该用户名下（未软删）key 总数
	KeysTruncated bool  // true = Keys 只含前 MaxStatsListLimit 个 key（显式截断）
}
