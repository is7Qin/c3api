// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// 组织倍率（政策轴，spec 2026-12-12-org-shared-balance P1）的门禁：
//   - **全矩阵对拍门**：billing.EffectiveMultiplier 与 domain.EffectiveMultiplier
//     （参考实现）在 16 格上逐值相等；
//   - **A 层性能门**：命中路径 AllocsPerRun==0（只放确定性判据，绝对 ns 不进默认
//     测试——本仓已因绝对 ns 假红多次）；
//   - 无组织部署的闸门（hasOrgPolicy==false ⇒ org 分支整段跳过）与 policy 装载失败的
//     fail-safe（保留旧政策视图、绝不阻断用户倍率）。

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// orgMultState 一格对拍输入：用户覆盖 / 组织授予 / 组默认三层。
type orgMultState struct {
	userSet  bool
	userVal  int
	orgSet   bool
	orgVal   int
	groupSet bool
	groupVal int
}

// orgMultWant 参考判定（**测试自带**，不从被测实现反推）：
// 用户覆盖命中 → 用户值；否则 org ?? group ?? 10000。
func orgMultWant(s orgMultState) int {
	if s.userSet {
		return s.userVal
	}
	if s.orgSet {
		return s.orgVal
	}
	if s.groupSet {
		return s.groupVal
	}
	return 10000
}

// loadOrgMultState 把一格输入装进 Balances 快照（用户 1 / 组 1）。
func loadOrgMultState(t *testing.T, s orgMultState) *Balances {
	t.Helper()
	const userID, groupID = int64(1), int64(1)
	loader := fakeBalLoader{m: map[int64]int64{}}
	if s.userSet {
		loader.am = map[AssignmentKey]int{{UserID: userID, GroupID: groupID}: s.userVal}
	}
	if s.orgSet {
		loader.om = map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: true}}}
		loader.oam = []domain.OrgGroupGrant{{OrgID: 7, GroupID: groupID, Mult: s.orgVal}}
	}
	if s.groupSet {
		loader.gm = map[int64]int{groupID: s.groupVal}
	}
	b := NewBalances(loader, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	return b
}

// TestOrgMultiplierParityMatrix 三层 precedence 的 16 格对拍（spec §6）：
// billing（快照查表）与 domain（纯函数参考实现）逐值相等。含两个边界：
// 「org 授予 0 ⇒ 免费」「user 0 覆盖 org 5000」。
func TestOrgMultiplierParityMatrix(t *testing.T) {
	const (
		userFree, userMult = 0, 3000
		orgFree, orgMult   = 0, 5000
		grpMult            = 15000
	)
	cases := []struct {
		name string
		s    orgMultState
	}{
		{"全无", orgMultState{}},
		{"仅组默认", orgMultState{groupSet: true, groupVal: grpMult}},
		{"仅组默认 0", orgMultState{groupSet: true, groupVal: orgFree}},
		{"仅组织", orgMultState{orgSet: true, orgVal: orgMult}},
		{"仅组织 0", orgMultState{orgSet: true, orgVal: orgFree}},
		{"组织覆盖组默认", orgMultState{orgSet: true, orgVal: orgMult, groupSet: true, groupVal: grpMult}},
		{"组织 0 覆盖组默认", orgMultState{orgSet: true, orgVal: orgFree, groupSet: true, groupVal: grpMult}},
		{"用户覆盖组织与组", orgMultState{userSet: true, userVal: userMult, orgSet: true, orgVal: orgMult, groupSet: true, groupVal: grpMult}},
		{"用户 0 覆盖组织", orgMultState{userSet: true, userVal: userFree, orgSet: true, orgVal: orgMult, groupSet: true, groupVal: grpMult}},
		{"用户 0 覆盖组默认", orgMultState{userSet: true, userVal: userFree, groupSet: true, groupVal: grpMult}},
		{"用户覆盖（无组织无组）", orgMultState{userSet: true, userVal: userMult}},
		{"用户 0（无组织无组）", orgMultState{userSet: true, userVal: userFree}},
		{"用户 + 组（无组织）", orgMultState{userSet: true, userVal: userMult, groupSet: true, groupVal: grpMult}},
		{"用户 + 组织（无组）", orgMultState{userSet: true, userVal: userMult, orgSet: true, orgVal: orgFree}},
		{"用户 0 + 组织 0", orgMultState{userSet: true, userVal: userFree, orgSet: true, orgVal: orgFree}},
		{"三层全 0", orgMultState{userSet: true, userVal: userFree, orgSet: true, orgVal: orgFree, groupSet: true, groupVal: orgFree}},
	}
	require.Len(t, cases, 16, "spec §6 的 16 格")

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := loadOrgMultState(t, c.s)
			got := b.EffectiveMultiplier(1, 1)
			require.Equal(t, orgMultWant(c.s), got, "参考实现")

			// 同时与 domain 纯函数对拍（用户层已命中的格不经过它）
			if !c.s.userSet {
				cand := domain.MultiplierCandidates{
					OrgMult: c.s.orgVal, OrgSet: c.s.orgSet,
					GroupMult: c.s.groupVal, GroupSet: c.s.groupSet,
				}
				require.Equal(t, domain.EffectiveMultiplier(cand), got,
					"billing 快照查表必须与 domain 纯函数逐值相等")
			}
		})
	}
}

// TestOrgMultiplierDisabledOrgIgnoresGrant kill switch：组织 disabled ⇒ 授予不算
// （倍率回退组默认）。判据来自政策域的 orgActive（与付款决议同源）。
func TestOrgMultiplierDisabledOrgIgnoresGrant(t *testing.T) {
	const userID, groupID = int64(1), int64(1)
	b := NewBalances(fakeBalLoader{
		m:   map[int64]int64{},
		om:  map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: false}}},
		oam: []domain.OrgGroupGrant{{OrgID: 7, GroupID: groupID, Mult: 5000}},
		gm:  map[int64]int{groupID: 15000},
	}, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.Equal(t, 15000, b.EffectiveMultiplier(userID, groupID),
		"disabled 组织的授予必须失效（回退组默认）")

	// 组织 active 时同一份授予必须生效（证明上一格不是「授予没装进去」）
	b2 := NewBalances(fakeBalLoader{
		m:   map[int64]int64{},
		om:  map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: true}}},
		oam: []domain.OrgGroupGrant{{OrgID: 7, GroupID: groupID, Mult: 5000}},
		gm:  map[int64]int{groupID: 15000},
	}, nil)
	require.NoError(t, b2.ReloadMultipliers(context.Background()))
	require.Equal(t, 5000, b2.EffectiveMultiplier(userID, groupID))
}

// TestOrgPolicyLoadFailureKeepsOldView policy 域装载失败 ⇒ 只 WARN + 保留旧政策
// 视图，**绝不**阻断用户/组倍率发布（新特性不许砸既有功能）。
func TestOrgPolicyLoadFailureKeepsOldView(t *testing.T) {
	const userID, groupID = int64(1), int64(1)
	b := NewBalances(fakeBalLoader{
		m:   map[int64]int64{userID: 100},
		om:  map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: true}}},
		oam: []domain.OrgGroupGrant{{OrgID: 7, GroupID: groupID, Mult: 5000}},
		gm:  map[int64]int{groupID: 15000},
	}, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.Equal(t, 5000, b.EffectiveMultiplier(userID, groupID))

	// LoadOrgPolicy 失败：用户/组倍率照常换代，政策视图沿用旧值。
	b.loader = fakeBalLoader{
		m:      map[int64]int64{userID: 999},
		gm:     map[int64]int{groupID: 12000},
		failAt: 4,
	}
	require.NoError(t, b.Reload(context.Background()), "政策域不参与 Reload ⇒ 必然成功")
	bal, ok := b.BalanceOf(userID)
	require.True(t, ok)
	require.Equal(t, int64(999), bal, "用户余额必须照常发布")
	require.Equal(t, 5000, b.EffectiveMultiplier(userID, groupID),
		"Reload 不装政策 ⇒ 旧政策视图原样保留（org 授予仍生效）")

	// LoadOrgGroupMultipliers 失败同样整域沿用旧值（两路是一个原子单元）。
	b.loader = fakeBalLoader{
		m:      map[int64]int64{userID: 111},
		om:     map[int64][]domain.OrgMembership{userID: {{OrgID: 9, OrgActive: true}}},
		failAt: 5,
	}
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.Equal(t, 5000, b.EffectiveMultiplier(userID, groupID), "授予集合仍沿用旧值")
}

// 组织停用只发一次失效；任何一路查询失败时，既有周期必须能独立恢复政策。
func TestOrgPolicyRetriesOnPeriodicTick(t *testing.T) {
	for _, c := range []struct {
		name   string
		failAt int
	}{{"groups", 2}, {"assignments", 3}, {"members", 4}, {"grants", 5}} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				l := &countingBalLoader{fakeBalLoader: fakeBalLoader{
					om:  domainOrgMemberships1(11, 7, true),
					oam: []domain.OrgGroupGrant{{OrgID: 7, GroupID: 1, Mult: 5000}},
					ofm: []domain.OrgFundMember{{OrgID: 7, UserID: 11, UseOrgBalance: true}},
					ow:  map[int64]int64{7: 200},
				}}
				b := NewBalances(l, nil)
				require.NoError(t, b.ReloadMultipliersStrict(ctx))
				require.NoError(t, b.ReloadOrgFunds(ctx))
				l.om = domainOrgMemberships1(11, 7, false)
				l.failAt = c.failAt
				err := b.ReloadMultipliers(ctx)
				if c.failAt < 4 {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				id, ok := b.ResolvePayer(11)
				require.True(t, ok, "失败后仍保留上次成功的政策")
				require.Equal(t, int64(7), id)
				require.Equal(t, 5000, b.EffectiveMultiplier(11, 1))

				// 耗掉首载和失效合并的 kick。虚拟时钟只推进周期，不再发事件。
				<-b.fundKick
				l.failAt = 0
				before := l.orgPolicyCalls.Load()
				worker := NewOrgFundLoader(b, time.Second, nil)
				require.NoError(t, worker.Start(ctx))
				<-time.After(1500 * time.Millisecond)
				id, ok = b.ResolvePayer(11)
				require.False(t, ok, "健康周期必须重读停用状态，不能等下一次写事件")
				require.Zero(t, id)
				require.Equal(t, 10000, b.EffectiveMultiplier(11, 1))
				<-time.After(2 * time.Second)
				cancel()
				require.NoError(t, worker.Close(t.Context()))
				require.Equal(t, before+1, l.orgPolicyCalls.Load(), "恢复后不再轮询政策")
				require.Equal(t, uint64(4), worker.Stats().Attempts, "首载 + 三个周期，无自激 kick")
			})
		})
	}
}

// TestEffectiveMultiplierNoAllocs 命中路径 0 alloc（A 层确定性判据）：无组织部署
// 只多一次 hasOrgPolicy 分支，命中路径仍是 1 次 map 读 + 早退。
func TestEffectiveMultiplierNoAllocs(t *testing.T) {
	b := loadOrgMultState(t, orgMultState{userSet: true, userVal: 3000})
	allocs := testing.AllocsPerRun(100, func() {
		if b.EffectiveMultiplier(1, 1) != 3000 {
			t.Fatal("unexpected multiplier")
		}
	})
	require.Zero(t, allocs, "EffectiveMultiplier 命中路径必须 0 分配")
}

// TestEffectiveMultiplierNoOrgsSkipsOrgBranch hasOrgPolicy==false 时 org 分支整段跳过：
// 用一个「成员表为空但授予表有行」的快照证明授予行**不可达**（没有成员就没
// 组织归属，orgAssign 不该被查）。
func TestEffectiveMultiplierNoOrgsSkipsOrgBranch(t *testing.T) {
	const userID, groupID = int64(1), int64(1)
	b := NewBalances(fakeBalLoader{
		m:   map[int64]int64{},
		oam: []domain.OrgGroupGrant{{OrgID: 7, GroupID: groupID, Mult: 0}},
		gm:  map[int64]int{groupID: 15000},
	}, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.Equal(t, 15000, b.EffectiveMultiplier(userID, groupID),
		"没有 active 成员 ⇒ hasOrgPolicy=false ⇒ org 授予不可达（组默认生效）")
}

// TestEffectiveMultiplierNoNewAllocsWithoutOrgs 无组织部署的分配不变（回归口径）：
// 未命中路径同样 0 分配（两个候选结构体是纯值，不逃逸）。
func TestEffectiveMultiplierNoNewAllocsWithoutOrgs(t *testing.T) {
	b := loadOrgMultState(t, orgMultState{groupSet: true, groupVal: 15000})
	allocs := testing.AllocsPerRun(100, func() {
		if b.EffectiveMultiplier(1, 1) != 15000 {
			t.Fatal("unexpected multiplier")
		}
	})
	require.Zero(t, allocs, "未命中路径也必须 0 分配")
}

// TestOrgMultiplierMultipleGrantsAndMemberships 折叠形状（X8+X17）的两条需求：
//  1. 一个组织多条授予 ⇒ 值内短切片按 group_id 精确命中（不再有第二张 map）；
//  2. 成员身份是切片 ⇒ 未来多组织放开后，disabled 组织在前、active 组织在后时
//     仍能取到 active 组织的授予（V1 单组织只是长度为 1 的特例）。
func TestOrgMultiplierMultipleGrantsAndMemberships(t *testing.T) {
	const userID = int64(1)
	loader := fakeBalLoader{
		m:  map[int64]int64{},
		gm: map[int64]int{1: 15000, 2: 12000, 3: 9000},
		om: map[int64][]domain.OrgMembership{userID: {
			// 第一个组织已 disabled：它的授予必须整体失效（kill switch）。
			{OrgID: 7, OrgActive: false, Grants: []domain.OrgGrant{{GroupID: 1, Mult: 5000}, {GroupID: 2, Mult: 100}}},
			// 第二个组织 active：命中它的授予。
			{OrgID: 8, OrgActive: true, Grants: []domain.OrgGrant{{GroupID: 2, Mult: 3000}, {GroupID: 3, Mult: 0}}},
		}},
		oam: []domain.OrgGroupGrant{
			{OrgID: 7, GroupID: 1, Mult: 5000}, {OrgID: 7, GroupID: 2, Mult: 100},
			{OrgID: 8, GroupID: 2, Mult: 3000}, {OrgID: 8, GroupID: 3, Mult: 0},
		},
	}
	b := NewBalances(loader, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.Equal(t, 15000, b.EffectiveMultiplier(userID, 1), "disabled 组织的授予不算（组默认）")
	require.Equal(t, 3000, b.EffectiveMultiplier(userID, 2), "命中 active 组织的第二条授予")
	require.Equal(t, 0, b.EffectiveMultiplier(userID, 3), "org 授予 0 = 免费")
	require.Equal(t, 10000, b.EffectiveMultiplier(userID, 9), "无授予无组默认 ⇒ ×1")
}

// TestHasOrgPolicyGateReadByHotPath hasOrgPolicy==false 时 org 分支**整段跳过**。生产里
// hasOrgPolicy 由 len(memberOrg)>0 推出，这里刻意构造「hasOrgPolicy=false 但成员表非空」的
// 不可能态：若热路径删掉闸门改为直接查成员表，本用例立刻红（R5 变异实证：删闸门
// 后原测试全绿）。
func TestHasOrgPolicyGateReadByHotPath(t *testing.T) {
	b := NewBalances(fakeBalLoader{m: map[int64]int64{}}, nil)
	b.mult.Store(&multipliers{
		assignments: map[AssignmentKey]int{},
		groups:      map[int64]int{1: 15000},
		memberOrg: map[int64][]domain.OrgMembership{1: {{
			OrgID: 7, OrgActive: true, Grants: []domain.OrgGrant{{GroupID: 1, Mult: 5000}},
		}}},
		hasOrgPolicy: false,
	})
	require.Equal(t, 15000, b.EffectiveMultiplier(1, 1),
		"hasOrgPolicy=false ⇒ org 分支不可达（组默认生效）")
}

// TestHasOrgPolicyIncludesDisabledOrgs hasOrgPolicy 的语义是「存在任何成员记录」，**不得**
// 收窄成「存在 active 组织」：否则组织被 disabled 后，其成员在 P3 会静默走个人
// 余额而不是 (0,false)（spec K14 kill switch / O4-F15 设计红线）。
func TestHasOrgPolicyIncludesDisabledOrgs(t *testing.T) {
	const userID = int64(1)
	b := NewBalances(fakeBalLoader{
		m:  map[int64]int64{},
		gm: map[int64]int{1: 15000},
		om: map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: false}}},
	}, nil)
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	snap := b.mult.Load()
	require.NotNil(t, snap)
	require.True(t, snap.hasOrgPolicy, "只有 disabled 组织成员时 hasOrgPolicy 仍必须为 true（不得按 status 收窄）")
}
