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

// OrgMaxGroups 单个组织可被授予的分组数上限（`PUT group-assignments` 是**整体替换**
// 语义 ⇒ 列表长度就是组织的授予规模上限）。这是**跨层唯一事实源**：service 的写面
// 校验（超限 400）与 repository 的 by-group 读面防御性 `LIMIT` 都引用本常量——
// 别再在 service/repository 各定义一份 100（曾经双份：orgMaxGroups /
// orgReportMaxGroupRows；门禁 TestOrgMaxGroupsSingleSource 钉住只此一处）。
//
// 为什么 100：spec K16-④ 的行数上界 `活跃 (org,group) 组合 × 24 × 天数` 直接由它派生；
// 它同时让「按组聚合」读面天然 ≤100 行（F2 有界读面的结构性前提）。
const OrgMaxGroups = 100

// OrgRole 组织成员角色（org_members.role）。owner = 组织控制者（V1 恰好一个）；
// member = 普通成员。角色词表**不是**状态枚举（不进 statusenum），它与
// `org_members_one_owner` 的部分唯一索引一起构成「一个组织一个 active owner」。
type OrgRole string

const (
	OrgRoleOwner  OrgRole = "owner"
	OrgRoleMember OrgRole = "member"
)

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

// OrgGrant 一条组织级分组授予（组 id + 万分数倍率）：装载期折进成员值
// （spec K6 政策域），热路径只做值内短切片扫描，不再有第二张 map。
type OrgGrant struct {
	GroupID int64
	Mult    int
}

// OrgMembership 政策域的一条成员身份：组织 id + 该组织**当前是否 active**
// （kill switch）+ 该组织的组织级分组授予（按 group_id 升序——装载 SQL 的
// ORDER BY org_id, group_id 保证，见 repository.OrgRepo.LoadOrgGroupMultipliers）。
//
// 成员身份是**切片**而不是单值（V1 部分唯一索引 org_members_active_user 保证长度
// ≤1）：未来放开多组织只需删那条部分唯一索引，政策域形状与热路径都不用重开
// （O5/O3 的「多组织形状阻碍」由本形状结构性消除）。grants 切片在同一组织的
// 多个成员间共享（只读，不复制）。
type OrgMembership struct {
	OrgID     int64
	OrgActive bool
	Grants    []OrgGrant
}

// OrgGroupGrant 装载器返回的一条组织级分组授予行（org_id + 组 + 万分数；
// 装载顺序由 SQL 的 ORDER BY org_id, group_id 保证）。
type OrgGroupGrant struct {
	OrgID   int64
	GroupID int64
	Mult    int
}

// OrgGrantedGroup 用户经 active 组织获得的一条分组授予（**语义 A 的唯一值类型**：
// 可见性与展示倍率都由这一份行集派生）。
//
// PriceMultiplier nil = 授予但**不改价格**（组仍可见，价格回退组默认）；非 nil =
// 万分数（0 = 该组对组织成员免费）。这解决了旧实现「可见性查一条 SQL、倍率候选项
// 再查一条同形 SQL」的双份判据（X6+X9）。
type OrgGrantedGroup struct {
	GroupID         int64
	PriceMultiplier *int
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
