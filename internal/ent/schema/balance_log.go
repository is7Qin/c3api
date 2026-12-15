// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// BalanceLog 永久余额（users.balance）的非 usage 变动记录表。
// 逐笔落库：注册默认余额 / 管理面建用户初始余额 / 管理面改余额 / 兑换码
// balance 型，与余额变更同事务提交。user_id 为普通列无 FK 边（对齐 usage_logs/
// err_logs 日志面：不做外键，避免删除耦合）。临时额度不入本表（temp_balances
// 自有行），usage 按次消费不入本表（已在 usage_logs）。普通表（非分区）：
// 低频（每用户个位数~百级行），无保留期/不 DROP，随 ent migrate 自动建表。
// 不回溯：存量用户无历史，表从空开始（fresh-setup）。
type BalanceLog struct{ ent.Schema }

func (BalanceLog) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id"),
		field.Int64("user_id"),       // 归属用户（普通列，无 FK 边）
		field.Int64("amount"),        // 有符号单位：+ 增加 / - 减少（1 USD = 1e9 单位；列名沿用历史 `amount`，见 domain.MoneyUnitsPerUSD）
		field.Int64("balance_after"), // 变更后 users.balance 快照（单位）
		// P4（2026-12-12-org-shared-balance）：多一个 org_transfer 值——组织转账双分录的
		// **用户侧**一行（in 为负、out 为正；组织侧分录在 org_balance_logs）。列是
		// `character varying`（0001 基线无 DB enum），本枚举只约束 ent 构建器，值必须
		// 与 domain.BalanceLogSource.Valid 的词表逐字一致（0020/0021 不涉及本列，纯 Go 侧扩展）。
		// 第五个值 `subscription_charge`（订阅扣款，D2a 升级折算的实收）与
		// `domain.BalanceLogSource.Valid` 逐字一致；列是 varchar 无 CHECK
		// （0001 的 `balance_logs.source`），故本枚举扩展**不**改 0001（`go generate`
		// 只重写 balancelog 包的枚举常量与谓词，见 §3 白名单）。
		field.Enum("source").Values("signup_default", "admin_create", "admin_adjust", "redemption", "org_transfer", "subscription_charge"),
		field.Int64("operator_id").Default(0),      // 0 = 系统/用户自助；>0 = platform_admin 用户 id（静态 admin token 路径 → 0）
		field.String("note").Optional().Nillable(), // 附加说明（兑换→兑换码文本；其余可空）
		field.Time("created_at").Default(time.Now),
	}
}

// Indexes 按用户分页（WHERE user_id EQ + ORDER BY id DESC）的索引载体。
func (BalanceLog) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("user_id", "id"),
	}
}
