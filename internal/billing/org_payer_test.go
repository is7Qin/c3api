// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// 付款主体决议（K4）与 org 车道门控（K7）的单元门禁（spec 2026-12-12-org-shared-balance
// §5/§7/§11）：
//   - ResolvePayer 真值表逐格（含 kill switch、无钱包、余额<=0、额度两态、视图 nil
//     的 fail-closed；**disabled × 成员未开启组织余额 × fallback 两态**——行序要求
//     「开关先于 kill switch」，反序会把个人付款打成 402，P3 裁决 P1-1）；
//   - HasOrgFunds 语义 = 「存在任何组织记录」（**不得**收窄成「存在 active 组织」）；
//   - SetOrg 定向刷新不污染同号 user 的余额快照（review-funds A3）；
//   - org 是既有 drain 循环的第三个 phase，`HasOrgFunds()==false` 时零调用（未启用零成本）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// newPayerBalances 载入政策域 + 资金域（两域独立发布，P3 形状）。
func newPayerBalances(t testing.TB, loader fakeBalLoader) *Balances {
	t.Helper()
	b := NewBalances(loader, nil)
	require.NoError(t, b.Reload(context.Background()))
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.NoError(t, b.ReloadOrgFunds(context.Background()))
	return b
}

// TestResolvePayerTruthTable K4 真值表逐行（顺序不可交换）。
func TestResolvePayerTruthTable(t *testing.T) {
	const (
		userID = int64(11)
		orgID  = int64(7)
	)
	member := func(active bool) map[int64][]domain.OrgMembership {
		return map[int64][]domain.OrgMembership{userID: {{OrgID: orgID, OrgActive: active}}}
	}
	fund := func(useBal, fallback bool, limit, used int64) []domain.OrgFundMember {
		return []domain.OrgFundMember{{OrgID: orgID, UserID: userID,
			UseOrgBalance: useBal, FallbackPersonal: fallback,
			SpendLimitMillis: limit, SpendUsedMillis: used}}
	}
	for _, c := range []struct {
		name   string
		load   fakeBalLoader
		want   int64
		wantOK bool
		why    string
	}{
		{
			name: "无组织部署_闸门短路", load: fakeBalLoader{m: map[int64]int64{userID: 5}},
			want: 0, wantOK: true, why: "两个域都没有成员 ⇒ 个人",
		},
		{
			name: "仅政策域是成员", load: fakeBalLoader{om: member(true)},
			want: 0, wantOK: false, why: "资金域已装载但缺成员 ⇒ 付款未定",
		},
		{
			name: "仅资金域是成员_政策域真空", load: fakeBalLoader{ofm: fund(false, true, 0, 0)},
			want: 0, wantOK: false, why: "缺政策成员时不可相信单侧的个人选择或回落",
		},
		{
			name: "仅资金域是成员_政策域有其他人", load: fakeBalLoader{
				om: domainOrgMemberships1(99, orgID, true), ofm: fund(true, false, 0, 0)},
			want: 0, wantOK: false, why: "组织成员证据必须按用户核对",
		},
		{
			name: "身份仅部分重合", load: fakeBalLoader{
				om:  map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: true}, {OrgID: 8, OrgActive: true}}},
				ofm: []domain.OrgFundMember{{UserID: userID, OrgID: 7}, {UserID: userID, OrgID: 9}}},
			want: 0, wantOK: false, why: "两侧身份未全部一致时不能采用第一条的个人付款选择",
		},
		{
			name: "非成员", load: fakeBalLoader{m: map[int64]int64{}, om: map[int64][]domain.OrgMembership{99: {{OrgID: orgID, OrgActive: true}}}},
			want: 0, wantOK: true, why: "没有成员身份 ⇒ 个人",
		},
		{
			name: "成员但不用组织余额", load: fakeBalLoader{
				om: member(true), ofm: fund(false, false, 0, 0), ow: map[int64]int64{orgID: 1000}},
			want: 0, wantOK: true, why: "use_org_balance=false ⇒ 个人（默认关）",
		},
		{
			name: "disabled_成员未开启组织余额_fallback_false", load: fakeBalLoader{
				om: member(false), ofm: fund(false, false, 0, 0), ow: map[int64]int64{orgID: 1000}},
			want: 0, wantOK: true,
			why: "spec §5 第 2 行（开关）先于第 3 行（kill switch）：组织 disabled 且成员从未开过组织余额 ⇒ 个人付款放行，" +
				"kill switch 只该停组织付款，不得把成员的个人付款打成 402（P3 裁决 P1-1）",
		},
		{
			name: "disabled_成员未开启组织余额_fallback_true", load: fakeBalLoader{
				om: member(false), ofm: fund(false, true, 0, 0), ow: map[int64]int64{orgID: 1000}},
			want: 0, wantOK: true,
			why: "disabled + 开关关 ⇒ (0,true) 个人（fallback 只在成员已选择组织付款时才有意义）",
		},
		{
			name: "正常组织付款", load: fakeBalLoader{
				om: member(true), ofm: fund(true, false, 0, 0), ow: map[int64]int64{orgID: 1000}},
			want: orgID, wantOK: true, why: "active + 用组织余额 + 有钱 + 额度不限 ⇒ (orgID,true)",
		},
		{
			name: "kill_switch_fallback_false", load: fakeBalLoader{
				om: member(false), ofm: fund(true, false, 0, 0), ow: map[int64]int64{orgID: 1000}},
			want: 0, wantOK: false, why: "组织 disabled + 不回落 ⇒ 必须组织但不可用（402，绝不静默扣个人）",
		},
		{
			name: "kill_switch_fallback_true", load: fakeBalLoader{
				om: member(false), ofm: fund(true, true, 0, 0), ow: map[int64]int64{orgID: 1000}},
			want: 0, wantOK: true, why: "disabled + fallback_personal ⇒ 回落个人",
		},
		{
			name: "无钱包行_fallback_false", load: fakeBalLoader{
				om: member(true), ofm: fund(true, false, 0, 0), ow: map[int64]int64{}},
			want: 0, wantOK: false, why: "钱包行缺失（数据损坏）⇒ fail-closed，不回落",
		},
		{
			name: "余额为0_fallback_true", load: fakeBalLoader{
				om: member(true), ofm: fund(true, true, 0, 0), ow: map[int64]int64{orgID: 0}},
			want: 0, wantOK: true, why: "balance<=0 ⇒ (0, fallback_personal)",
		},
		{
			name: "额度用尽_fallback_false", load: fakeBalLoader{
				om: member(true), ofm: fund(true, false, 100, 100), ow: map[int64]int64{orgID: 1000}},
			want: 0, wantOK: false, why: "used == limit ⇒ BudgetGate 假（严格小于才放行）",
		},
		{
			name: "额度未满", load: fakeBalLoader{
				om: member(true), ofm: fund(true, false, 100, 99), ow: map[int64]int64{orgID: 1000}},
			want: orgID, wantOK: true, why: "used < limit ⇒ 放行",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newPayerBalances(t, c.load)
			got, ok := b.ResolvePayer(userID)
			require.Equal(t, c.want, got, c.why)
			require.Equal(t, c.wantOK, ok, c.why)
		})
	}
}

func TestResolvePayerOrganizationSwitch(t *testing.T) {
	for _, order := range []string{"policy-first", "funds-first"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			l := fakeBalLoader{
				om:  domainOrgMemberships1(11, 7, true),
				ofm: []domain.OrgFundMember{{UserID: 11, OrgID: 7, UseOrgBalance: true, FallbackPersonal: true}},
				ow:  map[int64]int64{7: 200, 8: 500},
			}
			b := NewBalances(&l, nil)
			require.NoError(t, b.ReloadMultipliersStrict(ctx))
			require.NoError(t, b.ReloadOrgFunds(ctx))
			id, ok := b.ResolvePayer(11)
			require.True(t, ok)
			require.Equal(t, int64(7), id)

			l.om = domainOrgMemberships1(11, 8, true)
			l.ofm[0].OrgID = 8
			first, second := b.ReloadMultipliers, b.ReloadOrgFunds
			if order == "funds-first" {
				first, second = second, first
			}
			require.NoError(t, first(ctx))
			id, ok = b.ResolvePayer(11)
			require.Zero(t, id)
			require.False(t, ok, "7→8 切换期间旧组织的回落许可不能跨组织生效")
			require.NoError(t, second(ctx))
			id, ok = b.ResolvePayer(11)
			require.True(t, ok)
			require.Equal(t, int64(8), id)
		})
	}
}

func BenchmarkResolvePayer(b *testing.B) {
	for _, name := range []string{"no-org", "member"} {
		b.Run(name, func(b *testing.B) {
			var loader fakeBalLoader
			if name == "member" {
				loader.om = domainOrgMemberships1(11, 7, true)
				loader.ofm = []domain.OrgFundMember{{UserID: 11, OrgID: 7, UseOrgBalance: true}}
				loader.ow = map[int64]int64{7: 200}
			}
			bal := newPayerBalances(b, loader)
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := bal.ResolvePayer(11); !ok {
					b.Fatal("expected payer")
				}
			}
		})
	}
}

// TestResolvePayerNilFundViewFailsClosed 资金域首载失败（视图 nil）时，成员必须
// fail-closed：返回 (0,false) ⇒ 402。fail-open 会**静默扣成员个人余额**（S-N2 的
// 原样复现），所以这一格是资金面最高风险的分支之一。
func TestResolvePayerNilFundViewFailsClosed(t *testing.T) {
	const userID = int64(11)
	b := NewBalances(fakeBalLoader{
		om: map[int64][]domain.OrgMembership{userID: {{OrgID: 7, OrgActive: true}}},
		m:  map[int64]int64{userID: 500},
	}, nil)
	require.NoError(t, b.Reload(context.Background()))
	require.NoError(t, b.ReloadMultipliers(context.Background())) // 政策域在；资金域未载
	_, ok := b.ResolvePayer(userID)
	require.False(t, ok, "资金视图 nil + 成员 ⇒ 必须 fail-closed（不得默认个人）")
	// 非成员不受影响（第 1/2 行已返回个人）。
	got, ok := b.ResolvePayer(999)
	require.Zero(t, got)
	require.True(t, ok)
}

// TestSetOrgDoesNotPolluteUserBalance 同号 id 双主体（P3 硬门）：org id 与某 user id
// 相同时，SetOrg 不得污染 BalanceOf(userID)。
func TestSetOrgDoesNotPolluteUserBalance(t *testing.T) {
	const sameID = int64(7)
	b := NewBalances(fakeBalLoader{
		m:   map[int64]int64{sameID: 123},
		ow:  map[int64]int64{sameID: 999},
		ofm: []domain.OrgFundMember{{OrgID: sameID, UserID: 42, UseOrgBalance: true}},
		om:  map[int64][]domain.OrgMembership{42: {{OrgID: sameID, OrgActive: true}}},
	}, nil)
	require.NoError(t, b.Reload(context.Background()))
	require.NoError(t, b.ReloadMultipliers(context.Background()))
	require.NoError(t, b.ReloadOrgFunds(context.Background()))

	b.SetOrg(sameID, 456)
	bal, ok := b.BalanceOf(sameID)
	require.True(t, ok)
	require.Equal(t, int64(123), bal, "SetOrg 绝不能改写用户余额快照（org 与 user 是两个命名空间）")
	// 组织侧真的被刷新了：预检路径读 wallets。
	got, payerOK := b.ResolvePayer(42)
	require.Equal(t, sameID, got)
	require.True(t, payerOK)
}

// TestHasOrgFundsMeansAnyOrgRecord HasOrgFunds 语义 = **存在任何组织记录**（钱包行恒存在
// ⇒ org_wallets 非空即可证）：不得收窄成「存在 active 组织」——组织全部 disabled 时
// 仍可能有存量未结算 org 行，org 车道必须继续跑。
func TestHasOrgFundsMeansAnyOrgRecord(t *testing.T) {
	b := NewBalances(fakeBalLoader{}, nil)
	require.NoError(t, b.ReloadOrgFunds(context.Background()))
	require.False(t, b.HasOrgFunds(), "空库：没有组织记录 ⇒ org phase 整段跳过")

	// 只有一个 disabled 组织（无 active 成员、无资金事实）：钱包行仍在。
	b2 := NewBalances(fakeBalLoader{ow: map[int64]int64{7: 0}}, nil)
	require.NoError(t, b2.ReloadOrgFunds(context.Background()))
	require.True(t, b2.HasOrgFunds(), "存在组织记录（钱包行）⇒ HasOrgFunds 必须为真（不得收窄成 active 组织）")
}

// TestBudgetGate K8 两态判据。
func TestBudgetGate(t *testing.T) {
	require.True(t, BudgetGate(0, 0), "0 = 不限")
	require.True(t, BudgetGate(0, 1_000_000), "0 = 不限（已用多少都放行）")
	require.True(t, BudgetGate(100, 99))
	require.False(t, BudgetGate(100, 100), "在途允许超额：used == limit 即不再放行（严格小于）")
	require.False(t, BudgetGate(100, 101))
}

// TestSettleOrgPhaseGated org phase 的 HasOrgFunds 门控：未启用组织时**零调用**（一次
// atomic load 门控），启用后走到 SettleOrgBatch（K7「未启用零成本」的结构证据）。
func TestSettleOrgPhaseGated(t *testing.T) {
	store := newFakeLedgerStore()
	f := newFlusherWith(store, map[int64]int64{}, nil)

	var failedB, failedF, failedO [settleParallelism]bool
	f.consumeBatchFiltered(context.Background(), &failedB, &failedF, &failedO)
	require.Zero(t, store.orgCalls, "HasOrgFunds()==false ⇒ org phase 整段跳过（不发 SQL、不建 goroutine）")

	// 载入一个组织钱包 ⇒ 门开（即便没有 org 行，也会调用一次语句，返回 0 行进）。
	require.NoError(t, f.bal.ReloadOrgFunds(context.Background()))
	// 用只含钱包的组织 loader：直接替换视图（fakeBalLoader 的 ow）。
	f.bal = NewBalances(fakeBalLoader{ow: map[int64]int64{7: 0}}, nil)
	require.NoError(t, f.bal.ReloadOrgFunds(context.Background()))
	require.True(t, f.bal.HasOrgFunds())
	f.consumeBatchFiltered(context.Background(), &failedB, &failedF, &failedO)
	require.Equal(t, settleParallelism, store.orgCalls, "HasOrgFunds()==true ⇒ K 桶各调用一次 org 车道")
}

// TestResolvePayerPolicyUnloadedFailsClosedForMembers（AX4）：「政策域空」不得被
// 读成「没有组织」⇒ 组织成员静默按个人扣费（S-N2 形态）。
//
// 关键格：余额刷新（Reload，loadPolicy=false）会**发布**一份空政策视图（指针非
// nil、policyLoaded=false）。修前 ResolvePayer 只看 hasOrgs「false ⇒ 个人」，
// 这个窗口里成员会被静默扣个人余额；修后 policyLoaded=false 走保守决议，资金域
// 已证明成员 ⇒ fail-closed (0,false) ⇒ 402。
func TestResolvePayerPolicyUnloadedFailsClosedForMembers(t *testing.T) {
	const (
		userID = int64(11)
		orgID  = int64(7)
	)
	b := NewBalances(fakeBalLoader{
		failAt: 4, // LoadOrgPolicy 失败（政策域从未装载成功）
		m:      map[int64]int64{userID: 500},
		ofm:    []domain.OrgFundMember{{OrgID: orgID, UserID: userID, UseOrgBalance: true}},
		ow:     map[int64]int64{orgID: 1000},
	}, nil)
	// 余额刷新先行：即使政策域没装载，Reload 也会发布「空政策视图」指针。
	require.NoError(t, b.Reload(context.Background()))
	require.NoError(t, b.ReloadOrgFunds(context.Background()))
	snap := b.mult.Load()
	require.NotNil(t, snap)
	require.False(t, snap.policyLoaded, "政策域装载失败 ⇒ policyLoaded 必须为 false")
	require.False(t, snap.hasOrgPolicy)

	_, ok := b.ResolvePayer(userID)
	require.False(t, ok,
		"政策域未装载 + 资金域证明成员 ⇒ 不得静默按个人结算（必须 fail-closed ⇒ 402）")

	// 非成员不受影响：两域都没有它的组织证据 ⇒ 个人（既有语义）。
	got, ok := b.ResolvePayer(999)
	require.Zero(t, got)
	require.True(t, ok)
}

// TestReloadMultipliersStrictFailsOnPolicyLoad（AX4）启动首载：政策域失败必须
// 返回 error（装配层据此拒绝启动）；运行期版本则 WARN + 保留旧视图、返回 nil。
// 两条路径的差异就是「首载没有旧视图可保留」这一个事实。
func TestReloadMultipliersStrictFailsOnPolicyLoad(t *testing.T) {
	ctx := context.Background()
	b := NewBalances(fakeBalLoader{failAt: 4}, nil)

	err := b.ReloadMultipliersStrict(ctx)
	require.Error(t, err, "启动首载：政策域失败必须 fail-fast（返回 error）")
	require.Contains(t, err.Error(), "org policy initial load")
	require.Nil(t, b.mult.Load(), "fail-fast 路径不得发布任何政策视图")

	// 运行期版本：同一失败只 WARN（保留旧视图），返回 nil —— 不得把稳态抖动放大成启动级。
	require.NoError(t, b.ReloadMultipliers(ctx))
	snap := b.mult.Load()
	require.NotNil(t, snap)
	require.False(t, snap.policyLoaded, "运行期失败也没有成功装载过 ⇒ policyLoaded 仍为 false")
}
