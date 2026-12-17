// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package statusenum 定义 Ent schema 与领域层共享的实体状态和余额变动来源枚举。
//
// 为什么单独一个包：这些值必须有两类消费者，而它们**不能**互相依赖——
//
//   - `internal/ent/schema` 用它声明 Ent 枚举。它是 codegen 的**输入**，
//     若为此依赖 `internal/domain`，整个 schema 包会被拖进 domain 的 200+ 个
//     传递依赖（实测含 crypto、net/http、sjson）——一个只声明几个字符串常量的包
//     不该背这些运行时。
//   - `internal/domain` 用它承载业务类型。domain 才是重的一侧。
//
// 把值放在双方都能依赖的中立叶子里，`domain` 做**类型别名**，
// `ent/schema` 直接引用本包 —— 单一事实源不变，依赖方向变干净。
// 与 `internal/modelmap` / `internal/identityenv` / `internal/codexproto` 同范式。
//
// ⚠ 本包**零内部依赖**（只 import stdlib）。加任何 `internal/*` 或 `pkg/*` 之前先问：
// 这些枚举值还需要知道别的什么吗？
package statusenum

// UserStatus 用户状态。
type UserStatus string

const (
	UserStatusActive   UserStatus = "active"
	UserStatusDisabled UserStatus = "disabled"
)

// Valid 报告 s 是否是已知的用户状态。
func (s UserStatus) Valid() bool {
	switch s {
	case UserStatusActive, UserStatusDisabled:
		return true
	}
	return false
}

// KeyStatus 客户端 key 状态。
type KeyStatus string

const (
	KeyStatusActive   KeyStatus = "active"
	KeyStatusDisabled KeyStatus = "disabled"
)

// Valid 报告 s 是否是已知的 key 状态。
func (s KeyStatus) Valid() bool {
	switch s {
	case KeyStatusActive, KeyStatusDisabled:
		return true
	}
	return false
}

// ManagementKeyStatus 管理 key（mk-）状态。active = 可用；disabled = 软禁用
// （快照即时 401，可再启用），区别于删除（软删，不可逆撤销）。
type ManagementKeyStatus string

const (
	ManagementKeyStatusActive   ManagementKeyStatus = "active"
	ManagementKeyStatusDisabled ManagementKeyStatus = "disabled"
)

// Valid 报告 s 是否是已知的管理 key 状态。
func (s ManagementKeyStatus) Valid() bool {
	switch s {
	case ManagementKeyStatusActive, ManagementKeyStatusDisabled:
		return true
	}
	return false
}

// RedemptionStatus 兑换码状态。
type RedemptionStatus string

const (
	RedemptionStatusActive   RedemptionStatus = "active"
	RedemptionStatusDisabled RedemptionStatus = "disabled"
)

// Valid 报告 s 是否是已知的兑换码状态。
func (s RedemptionStatus) Valid() bool {
	switch s {
	case RedemptionStatusActive, RedemptionStatusDisabled:
		return true
	}
	return false
}

// OrgStatus 组织生命周期状态（organizations.status）。active = 正常；disabled =
// kill switch（组织的授予与倍率权益整体失效，P3 起还会在付款决议首判）。
type OrgStatus string

const (
	OrgStatusActive   OrgStatus = "active"
	OrgStatusDisabled OrgStatus = "disabled"
)

// Valid 报告 s 是否是已知的组织状态。
func (s OrgStatus) Valid() bool {
	switch s {
	case OrgStatusActive, OrgStatusDisabled:
		return true
	}
	return false
}

// OrgMembershipStatus 组织成员状态（org_members.status）。removed = 软移除：
// 成员行保留（审计与重新入组的锚），但不再算成员、不参与倍率装载。
type OrgMembershipStatus string

const (
	OrgMembershipStatusActive  OrgMembershipStatus = "active"
	OrgMembershipStatusRemoved OrgMembershipStatus = "removed"
)

// BalanceLogSource 永久余额变动来源（balance_logs.source）。
type BalanceLogSource string

const (
	BalanceSourceSignupDefault      BalanceLogSource = "signup_default"
	BalanceSourceAdminCreate        BalanceLogSource = "admin_create"
	BalanceSourceAdminAdjust        BalanceLogSource = "admin_adjust"
	BalanceSourceRedemption         BalanceLogSource = "redemption"
	BalanceSourceOrgTransfer        BalanceLogSource = "org_transfer"
	BalanceSourceSubscriptionCharge BalanceLogSource = "subscription_charge"
)

// Valid 报告 s 是否是已知的余额变动来源。
func (s BalanceLogSource) Valid() bool {
	switch s {
	case BalanceSourceSignupDefault, BalanceSourceAdminCreate,
		BalanceSourceAdminAdjust, BalanceSourceRedemption, BalanceSourceOrgTransfer,
		BalanceSourceSubscriptionCharge:
		return true
	}
	return false
}
