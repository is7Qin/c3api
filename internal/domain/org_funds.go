// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import "time"

// 组织**资金轴**值类型与词表（spec 2026-12-12-org-shared-balance §3 K4/K7/K8、
// §4.4、§7，P3）。
//
// 与 org.go 的分工：org.go 是政策轴（成员集合/倍率），本文件是结算主体（钱包/
// 应收/流水/成员额度）。两者共享的只有一个 org id 与 org_members 行——政策域
// 与资金域按指针独立发布（K6），本文件不引入任何跨域复合类型。

// OrgFundMember 资金域的一条成员事实（装载自
// `org_members LEFT JOIN org_wallets`，spec §10 冻结形状）。
//
// **不含 balance**：余额在 OrgFundView 的钱包表里（`*atomic.Int64` 原地刷新），
// 成员行只承载「谁用组织余额 + 额度两态」。装载 SQL 必须 LEFT JOIN + COALESCE：
// 内连接会把 disabled 组织/无钱包成员整行滤掉 ⇒ 组织拒付静默变成扣个人钱。
type OrgFundMember struct {
	OrgID            int64
	UserID           int64
	UseOrgBalance    bool
	FallbackPersonal bool
	SpendLimitMillis int64
	SpendUsedMillis  int64
	// WalletBalance 装载期的 COALESCE(w.balance, 0)：**只是 LEFT JOIN 的形状见证**
	// （钱包行缺失时给 fail-closed 的 0，而不是把成员行丢掉）。热路径余额读
	// OrgFundView.wallets（结算后 SetOrg 原地刷新），不读本字段。
	WalletBalance int64
}

// OrgWallet 组织钱包行（org_wallets，**每组织恒有一行**——迁移回填 + 建组织同事务
// 插入；缺行只剩数据损坏一种可能）。金额单位一律单位。
//
// balance/receivables 由 DB CHECK 保证 >= 0（不透支是结构约束，不是校验）；
// settled_cost_total 是封账累加器（只增），对账主判据用它而不是 Σusage_logs.cost
// （30d 日分区会被 DROP）。
type OrgWallet struct {
	OrgID            int64
	Balance          int64
	Receivables      int64
	SettledCostTotal int64
	UpdatedAt        time.Time
}

// OrgBalanceLog 组织资金流水行（org_balance_logs）。kind 词表的唯一来源就是下面
// 五个常量 + 结算欠款行：DB 列是**形状** CHECK 不是值域枚举，拼写错误不会报错，
// 只能靠 Go 侧常量收敛（守恒/对账等式直接用它们聚合）。
type OrgBalanceLog struct {
	ID               int64
	OrgID            int64
	Kind             string
	Amount           int64
	BalanceAfter     int64
	ReceivablesAfter int64
	// Covered/last_usage_id 仅 settle_arrears 用：covered = 本批实际覆盖额，
	// last_usage_id = 本批最大 usage id（按 (covered, last_usage_id) 可从
	// usage_logs 重放「哪些行进了应收」——全库没有第二份记录）。
	Covered     *int64
	LastUsageID *int64
	RequestKey  *string
	ActorID     *int64
	Memo        *string
	CreatedAt   time.Time
}

// 组织资金流水 kind 词表（**唯一来源**：service 白名单、repository 写点、守恒/
// 对账等式三处共用这些常量）。DB 只有形状 CHECK ⇒ 别处写字面量 = 拼错了没人拦。
const (
	// OrgBalanceKindAdminCredit 管理面充值（先抵应收、余量入余额）。
	OrgBalanceKindAdminCredit = "admin_credit"
	// OrgBalanceKindAdminDebit 管理面扣款（balance >= amount 前置）。
	OrgBalanceKindAdminDebit = "admin_debit"
	// OrgBalanceKindWriteOff 核销应收（receivables -= amount）。
	OrgBalanceKindWriteOff = "write_off"
	// OrgBalanceKindTransferIn 转账入（P4 owner 面；先抵应收）。
	OrgBalanceKindTransferIn = "transfer_in"
	// OrgBalanceKindTransferOut 转账出（P4 owner 面；双分录）。
	OrgBalanceKindTransferOut = "transfer_out"
	// OrgBalanceKindSettleArrears 结算欠款行（**结算路径唯一写入的流水**：
	// 仅 shortfall>0 时写一行；欠款期余额恒 0 ⇒ 组织不可用 ⇒ 不产生新 org 行，
	// 行数上界 = 爆发次数）。
	OrgBalanceKindSettleArrears = "settle_arrears"
	// OrgBalanceKindBudgetReset 成员额度重置审计行（P3 的 budget/reset 端点：
	// P4 才建 org_audit_log，P3 期间用本表承载唯一清零写点的审计）。amount 记
	// 被清掉的累计已用额（信息值），**不属于**对账等式的 I/O/WO 任何一面。
	OrgBalanceKindBudgetReset = "budget_reset"
)

// OrgFundsInflowKinds 对账恒等式的 I 面（入金）。
var OrgFundsInflowKinds = []string{OrgBalanceKindAdminCredit, OrgBalanceKindTransferIn}

// OrgFundsOutflowKinds 对账恒等式的 O 面（出金）。
var OrgFundsOutflowKinds = []string{OrgBalanceKindAdminDebit, OrgBalanceKindTransferOut}

// PayerKindOrg 是 `usage_logs.payer_kind` 的**唯一非 NULL 值**（spec 2026-12-12
// §4.3 K2：0017 的 CHECK 只允许它）。出生盖章在 `internal/proxy`，报表徽标
// （`PayerIsOrg`）与读取面都消费本常量——别处写 "org" 字面量 = 第二份词表。
const PayerKindOrg = "org"

// PayerIsOrg 该用量行是否为**组织付款**（出生定态；结算侧不重解析）。
//
// 只投影**布尔**：组织 id（PayerID）不得出现在用户面/日志面的任何响应里
// （spec §9.3「不泄露 org id」——徽标只显示「组织」）。
func (l *UsageLog) PayerIsOrg() bool {
	return l.PayerKind != nil && *l.PayerKind == PayerKindOrg
}

// OrgSettlementSummary 组织车道结算语句结果（K7：**独立 summary 类型**，禁止把
// org id 喂 `Balances.Set`——那会污染同号 user 的余额快照）。
//
//   - Wallets：被扣减的钱包 (orgID, balance_after) 定向刷新对（SetOrg）。
//   - Quarantined：幽灵行数（钱包行缺失 ⇒ 只标记 + 计数 + WARN，绝不回落成员个人）。
//   - ArrearsLogged：本语句写出的 settle_arrears 行数（可观测，非守恒项）。
type OrgSettlementSummary struct {
	BatchRows   int64
	Marked      int64
	Quarantined int64
	Wallets     []OrgWalletBalance
	// BudgetedMembers：本批累加 spend_used_millis 的成员数（额度守卫命中行）。
	BudgetedMembers int64
	// ArrearsLogged：本批写出的 settle_arrears 行数。
	ArrearsLogged int64
}

// OrgWalletBalance 组织钱包定向余额对（结算语句 covered RETURNING (oid,
// balance_after)）：SetOrg 用它刷新预检新鲜度（10s 装载间隙的危险窗）。
type OrgWalletBalance struct {
	OrgID   int64
	Balance int64
}

// OrgLedgerEntry 管理面组织台账行（GET /organizations/{id}/ledger 的搬运值）。
// 与 OrgBalanceLog 同形但独立：台账是**对外契约**，加内部列不进 API。
type OrgLedgerEntry struct {
	ID               int64
	Kind             string
	Amount           int64
	BalanceAfter     int64
	ReceivablesAfter int64
	Covered          *int64
	LastUsageID      *int64
	RequestKey       *string
	ActorID          *int64
	Memo             *string
	CreatedAt        time.Time
}

// OrgMemberFundPatch 成员资金面写入（PATCH /organizations/{id}/members/{userID}）：
// 三态指针（nil = 不改）。SpendLimitMillis 语义是 K8 两态（0 = 不限 / >0 = 上限），
// **写 0 必须同时清 spend_used_millis**（service 层判定，见 service.UpdateOrgMemberFunds）。
type OrgMemberFundPatch struct {
	OrgID            int64
	UserID           int64
	UseOrgBalance    *bool
	FallbackPersonal *bool
	SpendLimitMillis *int64
}
