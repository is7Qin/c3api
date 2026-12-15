// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import "time"

// BalanceLogSource 余额变动来源枚举（永久余额 users.balance 的非 usage 变动）。
type BalanceLogSource string

const (
	// BalanceSourceSignupDefault 注册默认余额（default_user_balance > 0）。
	BalanceSourceSignupDefault BalanceLogSource = "signup_default"
	// BalanceSourceAdminCreate 管理面建用户初始余额。
	BalanceSourceAdminCreate BalanceLogSource = "admin_create"
	// BalanceSourceAdminAdjust 管理面改余额（显式且实际变动）。
	BalanceSourceAdminAdjust BalanceLogSource = "admin_adjust"
	// BalanceSourceRedemption 兑换码兑换 balance 型。
	BalanceSourceRedemption BalanceLogSource = "redemption"
	// BalanceSourceOrgTransfer 组织转账双分录的用户侧一行（P4 owner 面）：
	// in = 调用者个人余额减少（amount 为负）；out = 目标成员个人余额增加。
	// org 关联写在 note（`organization #<id> transfer in|out`），组织侧分录在
	// `org_balance_logs(kind=transfer_in|transfer_out)`，同一事务。
	BalanceSourceOrgTransfer BalanceLogSource = "org_transfer"
	// BalanceSourceSubscriptionCharge 订阅扣款（D2a 升级折算的实收）：用户在
	// `POST .../change` 升级套餐时，应收 − 旧授信折抵 = 实收，从**永久余额**条件扣
	// （`UPDATE users SET balance = balance - $2 WHERE id = $1 AND balance >= $2`），
	// 与 `users.balance` 变更同事务落一行；`balance_after` 用扣款返回的新余额。
	// 续费/自动扣款（E）也复用本值。
	BalanceSourceSubscriptionCharge BalanceLogSource = "subscription_charge"
)

// Valid 六值枚举校验。词表必须与 `internal/ent/schema/balance_log.go` 的
// `source` 枚举 Values **逐字一致**（`balance_logs.source` 是无 CHECK 的 varchar，
// 唯一约束就是这两处；不同步 = 写面能过、读面枚举不认识）。
func (s BalanceLogSource) Valid() bool {
	switch s {
	case BalanceSourceSignupDefault, BalanceSourceAdminCreate,
		BalanceSourceAdminAdjust, BalanceSourceRedemption, BalanceSourceOrgTransfer,
		BalanceSourceSubscriptionCharge:
		return true
	}
	return false
}

// BalanceLog 余额变动记录（只读查询面：管理面 /api/admin/users/{id}/balance-logs）。
// 写面仅 CreateBalanceLog（标量参数构造）；每笔与其对应的 users.balance 变更
// 同事务提交。
type BalanceLog struct {
	ID           int64
	UserID       int64
	Amount       int64 // 单位，有符号：+ 增加 / - 减少
	BalanceAfter int64 // 变更后 users.balance 快照（单位）
	Source       BalanceLogSource
	OperatorID   int64   // 0 = 系统/用户自助；>0 = platform_admin 用户 id
	Note         *string // 附加说明（兑换→兑换码文本；其余可空）
	CreatedAt    time.Time
}
