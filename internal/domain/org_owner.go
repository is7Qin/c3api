// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// 组织 **owner 面**（spec 2026-12-12-org-shared-balance §9.2 P4 / §19）的值类型与词表：
// 邀请生命周期、组织审计、成员 roster、转账（in/out）、成员本人面（/api/user/me/*）。
//
// 与 org.go / org_funds.go 的分工：org.go 是政策轴（身份/成员/倍率），org_funds.go 是
// 结算主体（钱包/流水/额度），本文件是 P4 的**授权与资金命令面**值类型。三者共享的只有
// org id 与 org_members 行。
//
// 金额单位一律毫分（int64）；`OrgAuditAction*` 与 `OrgBalanceKind*` 是同一纪律下的
// **Go 侧词表唯一来源**（DB 只有形状 CHECK ⇒ 别处写字面量 = 拼错了没人拦）。

import "time"

// OrgInviteStatus 邀请生命周期状态（`org_invites.status`，值域 CHECK 与迁移
// 0019 逐字一致）。状态机：pending → accepted|declined|revoked|expired（终态不再迁移；
// resend 只刷新 pending 行的 token/expires_at，不改状态）。
type OrgInviteStatus string

const (
	OrgInviteStatusPending  OrgInviteStatus = "pending"
	OrgInviteStatusAccepted OrgInviteStatus = "accepted"
	OrgInviteStatusDeclined OrgInviteStatus = "declined"
	OrgInviteStatusRevoked  OrgInviteStatus = "revoked"
	OrgInviteStatusExpired  OrgInviteStatus = "expired"
)

// Valid 五值枚举校验（与 0019 的 CHECK 同集合）。
func (s OrgInviteStatus) Valid() bool {
	switch s {
	case OrgInviteStatusPending, OrgInviteStatusAccepted, OrgInviteStatusDeclined,
		OrgInviteStatusRevoked, OrgInviteStatusExpired:
		return true
	}
	return false
}

// OrgInvite 邀请行（`org_invites`）。**库内只有 token_hash**，明文 token 只出现在
// 邀请邮件里、永不回显（按 token accept 的结构前提，review-authz S3）。
//
// **没有 role 字段**：邀请恒为 member（邀请表不存 role 列）——既消灭「造一条 owner
// 邀请」的越权面，也免掉一个值域枚举的 contract 债。
type OrgInvite struct {
	ID              int64
	OrgID           int64
	EmailNormalized string // 折叠后的登录邮箱（lower(trim(email))）
	InvitedBy       int64
	Status          OrgInviteStatus
	TokenHash       string // sha256 hex；仅服务层可见，**不进任何响应**
	ExpiresAt       time.Time
	AcceptedAt      *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// OrgInviteSecret 服务层内部产物：新建/重发的邀请 + 明文 token（只用于邮件投递，
// 立刻从内存丢弃；HTTP 响应只带 OrgInviteCreated.EmailSent）。
type OrgInviteSecret struct {
	Invite *OrgInvite
	Token  string
}

// MyInvitation 发给当前登录用户的一条邀请（本人面视图）。**不暴露邀请 id 与 token**
// （accept/decline 用邮件里的 token）；org_id 只用于服务层内部，不投影到契约。
type MyInvitation struct {
	OrgID     int64
	OrgName   string
	Status    OrgInviteStatus
	ExpiresAt time.Time
	CreatedAt time.Time
}

// OrgAuditAction 组织审计动作（`org_audit_log.action`，形状 CHECK）。P4 的写点：
// 转账双分录、成员软删、成员资金面、额度重置、组织改名、邀请创建/撤销/接受。
type OrgAuditAction string

const (
	OrgAuditActionTransferIn   OrgAuditAction = "transfer_in"
	OrgAuditActionTransferOut  OrgAuditAction = "transfer_out"
	OrgAuditActionMemberRemove OrgAuditAction = "member_remove"
	OrgAuditActionMemberFunds  OrgAuditAction = "member_funds"
	OrgAuditActionBudgetReset  OrgAuditAction = "budget_reset"
	OrgAuditActionInviteCreate OrgAuditAction = "invite_create"
	OrgAuditActionInviteRevoke OrgAuditAction = "invite_revoke"
	OrgAuditActionInviteAccept OrgAuditAction = "invite_accept"
	OrgAuditActionOrgPatch     OrgAuditAction = "org_patch"
)

// Valid 形状是否满足 0019 的 CHECK（`^[a-z_]{1,32}$`）；同时是词表收敛的兜底
// （常量拼错时至少与 DB 形状一致，业务拼写靠 code review + 对拍测试）。
func (a OrgAuditAction) Valid() bool {
	if len(a) == 0 || len(a) > 32 {
		return false
	}
	for _, r := range string(a) {
		if (r < 'a' || r > 'z') && r != '_' {
			return false
		}
	}
	return true
}

// OrgAuditEntry 组织审计行（`org_audit_log`）。PrevAmount = 动作前的金额基线
// （额度重置 = 被清掉的已用额；转账 = 动账前的组织钱包余额；其余动作可空）。
type OrgAuditEntry struct {
	ID           int64
	OrgID        int64
	ActorID      int64
	Action       OrgAuditAction
	TargetUserID *int64
	PrevAmount   *int64
	RequestKey   *string
	CreatedAt    time.Time
}

// OrgRosterMember 成员 roster 行（owner 面）。
//
// **UsageCount / SpentMillis 只聚合 `payer_kind='org' AND payer_id=本组织` 的行**——
// 绝不暴露成员个人消费（spec §9.3 硬约束）。usage_logs 是日分区，窗口 = 现存分区
// （保留期，默认 30d）。
type OrgRosterMember struct {
	UserID           int64
	Email            string
	Role             OrgRole
	UseOrgBalance    bool
	FallbackPersonal bool
	SpendLimitMillis int64
	SpendUsedMillis  int64
	UsageCount       int64
	SpentMillis      int64
}

// OrgOwnerSummary owner 可见的组织摘要（GET /api/user/org）：组织行 + 钱包 +
// 成员数 + pending 邀请数。成员面看不到其中任何一项（K10 白名单是结构性的）。
type OrgOwnerSummary struct {
	Organization   *Organization
	Wallet         *OrgWallet
	MemberCount    int64
	PendingInvites int64
}

// OrgTransferDirection 转账方向。
type OrgTransferDirection string

const (
	// OrgTransferDirectionIn 调用者**个人余额** → 组织（先抵应收再入余额）。
	OrgTransferDirectionIn OrgTransferDirection = "in"
	// OrgTransferDirectionOut 组织余额 → 成员/自己（1:1，平台不增值；spec §19 用户裁决）。
	OrgTransferDirectionOut OrgTransferDirection = "out"
)

// Valid 两值方向校验。
func (d OrgTransferDirection) Valid() bool {
	return d == OrgTransferDirectionIn || d == OrgTransferDirectionOut
}

// OrgTransferRequest 转账命令（HTTP 面解码后的服务层入参）。
// RequestKey **必填**（p2 幂等作用域 org_id）；TargetUserID 0 = 缺省（in ⇒ 调用者
// 自己；out ⇒ 调用者自己）。
type OrgTransferRequest struct {
	OrgID        int64
	ActorID      int64
	Direction    OrgTransferDirection
	AmountMillis int64
	RequestKey   string
	TargetUserID int64
	Memo         *string
}

// OrgTransferResult 转账结果。
//
// TargetFunds 是**目标成员**（out ⇒ 收款成员；in ⇒ 调用者自己）的额度与用量事实
// （与 roster 白名单同一集合）。**没有个人余额字段**：转出回执曾回显 targets 的
// users.balance（owner 转 1 毫分即可逐成员/随时间枚举他人钱包余额，F6 已删除）；
// 组织侧余额/应收由 Wallet 承载（owner 可见）。Duplicated = request_key 命中已有
// 流水（本次未动账，返回当前快照——与 P3 的 credit/debit 幂等重放语义逐字一致）。
type OrgTransferResult struct {
	Direction    OrgTransferDirection
	AmountMillis int64
	TargetUserID int64
	Wallet       *OrgWallet
	TargetFunds  OrgFundMember
	Duplicated   bool
}

// OrgMemberRemoval 成员软删结果（行保留，status=removed）。
type OrgMemberRemoval struct {
	UserID int64
	Status OrgMembershipStatus
}

// MyOrgMembership 成员本人面（GET /api/user/me/org）的字段白名单：
// **只有** role 与自己的付款/额度事实。禁 org_id/组织余额/应收/其它成员（K10）。
type MyOrgMembership struct {
	Role             OrgRole
	UseOrgBalance    bool
	FallbackPersonal bool
	SpendLimitMillis int64
	SpendUsedMillis  int64
}

// MyInvitationAcceptance 接受邀请后的结果（role 恒为 member）。
type MyInvitationAcceptance struct {
	OrgName string
	Role    OrgRole
}

// OrgMembershipFact 授权快照（auth.MembershipSnapshot）的一条成员事实：
// user → org + role。**独立于 billing 政策域的 OrgMembership**（后者面向热路径 payer
// 决议、不含 role；本类型面向授权，必须带 role）。
type OrgMembershipFact struct {
	UserID int64
	OrgID  int64
	Role   OrgRole
}
