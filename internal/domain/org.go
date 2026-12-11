// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"time"

	"github.com/is7qin/c3api/internal/statusenum"
)

// 组织（workspace-lite）的**政策域**值类型与唯一 precedence 实现。
//
// 组织是三个互不派生的事实（spec 2026-12-12-org-shared-balance §1）：成员集合、
// 结算主体、价格政策主体。本文件只承载**政策轴**（P1）：身份/角色/状态、组织级
// 分组倍率，以及三层 precedence 的唯一实现。payer/钱包/额度属 P2-P4，不在这里。

// OrgStatus 组织生命周期状态。canonical 定义在 internal/statusenum（Ent schema 与
// 领域层共享，schema 不能依赖本包）。别名而非新类型。
type OrgStatus = statusenum.OrgStatus

const (
	OrgStatusActive   = statusenum.OrgStatusActive
	OrgStatusDisabled = statusenum.OrgStatusDisabled
)

// OrgMembershipStatus 组织成员状态。removed = 软移除（行保留，不再算成员）。
type OrgMembershipStatus = statusenum.OrgMembershipStatus

const (
	OrgMembershipStatusActive  = statusenum.OrgMembershipStatusActive
	OrgMembershipStatusRemoved = statusenum.OrgMembershipStatusRemoved
)

// OrgRole 组织成员角色（org_members.role）。owner = 组织控制者（V1 恰好一个）；
// member = 普通成员。角色词表**不是**状态枚举（不进 statusenum），它与
// `org_members_one_owner` 的部分唯一索引一起构成「一个组织一个 active owner」。
type OrgRole string

const (
	OrgRoleOwner  OrgRole = "owner"
	OrgRoleMember OrgRole = "member"
)

// Valid 报告 r 是否是已知的组织成员角色。
func (r OrgRole) Valid() bool {
	switch r {
	case OrgRoleOwner, OrgRoleMember:
		return true
	}
	return false
}

// Organization 组织（organizations 行）。name 只做展示、**不唯一**——身份是 id。
type Organization struct {
	ID        int64
	Name      string
	Status    OrgStatus
	CreatedBy int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// OrgMember 组织成员（org_members 行）。Status = removed 的行保留（审计/重入组的
// 锚），但不参与任何装载。
type OrgMember struct {
	OrgID     int64
	UserID    int64
	Role      OrgRole
	Status    OrgMembershipStatus
	CreatedAt time.Time
	UpdatedAt time.Time
}

// OrgGroupAssignment 组织 → 分组的价格授予（org_group_assignments 行）：
// 分组专属倍率的挂载点从「用户」扩到「组织」，该组织下**全部活跃成员**共享。
// PriceMultiplier nil = 未设置（该组仍授予可见性，但价格回落组默认）；
// 0 = 该组对组织成员免费。
type OrgGroupAssignment struct {
	OrgID           int64
	GroupID         int64
	PriceMultiplier *int
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// OrgAssignKey 组织-组关联键（组织专属倍率按 (org, group) 挂载）。
//
// 与 AssignmentKey 分开是**结构性**的：后者的 UserID 装的是真正的用户 id，把
// org id 塞进 UserID 会让「用户 7」与「组织 7」在同一条查表路径上撞车，而两组
// 数据的语义（用户覆盖 vs 组织授予）完全不同。字段顺序同样有语义（位置字面量
// 不会因对调而编译报错），不得重排。
type OrgAssignKey struct {
	OrgID   int64
	GroupID int64
}

// OrgMemberPolicy 政策域的成员条目：成员所属组织 + 该组织**当前是否 active**。
//
// orgActive 折进这里（而不是等资金域给）是因为 kill switch 与倍率权益必须同源
// ——双源会在边界上分叉（spec §5）。成员行必然有组织行（装载 SQL 用内连接）。
type OrgMemberPolicy struct {
	OrgID     int64
	OrgActive bool
}

// MultiplierCandidates 有效倍率的三层候选（万分数）：组织授予 / 用户覆盖 /
// 组默认。**只含函数真正消费的字段**——用户层用「早退」表达命中（已命中就不进
// 结构），避免多一个恒真的 UserSet 死字段。
type MultiplierCandidates struct {
	OrgMult   int
	GroupMult int
	OrgSet    bool
	GroupSet  bool
}

// EffectiveMultiplier 有效价格倍率（万分数）的**唯一**定义：组织授予 > 组默认 >
// 10000（×1）。纯值、零分配、无 IO——热路径（billing）与两个展示面（用户组列表、
// 模型目录）都调它，等价性由 16 格对拍门钉住。
//
// 用户覆盖不在这里：billing 的命中路径是 `if v, ok := assignments[key]; ok {
// return v }`，命中即早退、不进本函数（spec K5：**逐字保留**那次 map 读 + 早退，
// 否则热路径 map 读 1→3）。
func EffectiveMultiplier(c MultiplierCandidates) int {
	if c.OrgSet {
		return c.OrgMult
	}
	if c.GroupSet {
		return c.GroupMult
	}
	return 10000
}
