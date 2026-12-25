// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// testEgressPool 是 fixture 的出口池（绝大多数用例不关心出口，直连即可）。只读
// 用途（Direct）——每个调度器另有自己的池，见 newFakeEgressPool。
var testEgressPool = newFakeEgressPool()

// directEgress 是不关心代理的测试 fixture 的默认出口。
func directEgress() accountEgress {
	return accountEgress{client: testEgressPool.Direct(), primaryOK: true}
}

func fixtureEgress(t *testing.T, pool EgressPool, a *domain.Account) accountEgress {
	t.Helper()
	eg, err := resolveAccountEgress(pool, a)
	require.NoError(t, err)
	return eg
}

// proxySched 构造注入了出口池的调度器（组 10，已武装编译道）。形参是端口而不是
// 具体实现：用例断言的四件事（Direct/For/Size/Detach 的语义）就是契约本身。
func proxySched(t *testing.T, pool EgressPool, accs ...*domain.Account) *Scheduler {
	t.Helper()
	cfg := testCfg()
	cfg.Egress = pool
	return newSchedWithCfg(t, cfg, newMemLoader(map[int64][]*domain.Account{10: accs}))
}

// proxyAcc 造一个绑定到 px 的账号（ProxyID 已落、Proxy 已展开——装载器的产物）。
func proxyAcc(t *testing.T, id int64, tpl *domain.Template, px *domain.Proxy) *domain.Account {
	t.Helper()
	a := acc(id, tpl, 4)
	proxyID := px.ID
	a.ProxyID = &proxyID
	a.Proxy = px
	return a
}

func multiEgressAccount(t *testing.T) *domain.Account {
	t.Helper()
	a := threeEgresses(acc(1, egressTestTpl(), 4))
	a.AdditionalProxies[0].Enabled = false
	a.IdentityRevision, a.FailureEpoch, a.BPSAuthEpoch = 13, 12, 11
	return a
}

func threeEgresses(a *domain.Account) *domain.Account {
	a.Proxy = egressTestProxy()
	a.ProxyID = new(a.Proxy.ID)
	a.AdditionalProxyIDs = []int64{8, 9}
	a.AdditionalProxies = []*domain.Proxy{
		{ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "p8.example", Port: 3128, Enabled: true},
		{ID: 9, Scheme: domain.ProxySchemeHTTP, Host: "p9.example", Port: 3128, Enabled: true},
	}
	return a
}

func TestMultiEgressFirstHopDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const chat = domain.FormatOpenAIChat
		a := threeEgresses(acc(1, egressTestTpl(), 4))
		*a.AdditionalProxies[0] = *a.Proxy
		a.AdditionalProxies[0].ID = 8 // same spec as 7
		b := *a
		b.ID = 2
		cfg := testCfg()
		cfg.Egress = newFakeEgressPool()
		s := newSchedWithCfg(t, cfg, newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}, 30: {&b}}))
		reserve := func(gid int64) (AttemptPlan, *Selection) {
			t.Helper()
			p, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(gid, string(chat), "gpt-4o"), Execution{HasAffinity: true}, Eligibility{})
			require.NoError(t, err)
			sel, _, err := s.ReserveAttempt(&p)
			require.NoError(t, err)
			require.NoError(t, FinalizeEgress(&p, sel, EgressHint{}))
			return p, sel
		}
		pa, first := reserve(10)
		require.EqualValues(t, 7, *first.ProxyID)
		errA := &egressapi.ProxyFailure{Key: a.Proxy.EgressSpec().Key()}
		now := time.Now()
		require.True(t, NoteProxyFailure(&pa, errA, now))
		require.True(t, NoteProxyFailure(&pa, errA, now.Add(-time.Second)), "late report cannot shorten avoidance")
		rt := pa.reserved.lease.acc.runtime
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			if !pa.egressSet.usable(rt, nil) || pa.egressSet.pick(rt, EgressHint{}, nil).id != 9 {
				t.Fatal("only the distinct healthy line may be selected")
			}
		}))
		first.Handle.Release()
		_, other := reserve(30)
		require.EqualValues(t, 7, *other.ProxyID, "another account may share the same transport")
		other.Handle.Release()
		<-time.After(5*time.Second - time.Nanosecond)
		pb, last := reserve(20)
		require.EqualValues(t, 9, *last.ProxyID, "all aliases and groups share avoidance")
		require.True(t, NoteProxyFailure(&pb, &egressapi.ProxyFailure{Key: a.AdditionalProxies[1].EgressSpec().Key()}, time.Now()))
		last.Handle.Release()
		p, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(chat), "gpt-4o"), Execution{}, Eligibility{})
		require.NoError(t, err)
		var scan FirstReservation
		_, _, err = s.ReserveFirst(&p, &scan)
		require.ErrorIs(t, err, RejectEgress)
		require.False(t, scan.Busy)
		require.Zero(t, p.ordinal)
		<-time.After(time.Nanosecond)
		_, recovered := reserve(10)
		require.EqualValues(t, 7, *recovered.ProxyID)
		recovered.Handle.Release()
		<-time.After(5*time.Second - time.Nanosecond)
		recovered = reserveEgress(t, s, chat, "gpt-4o", Execution{HasAffinity: true, AffinityHash: 2})
		require.EqualValues(t, 9, *recovered.ProxyID)
		recovered.Handle.Release()
	})
}

func TestRetryPreviousEgressIdentity(t *testing.T) {
	for _, mode := range []string{"direct", "single", "multi"} {
		t.Run(mode, func(t *testing.T) {
			a := acc(1, egressTestTpl(), 1)
			if mode == "single" {
				a = proxyAcc(t, 1, egressTestTpl(), egressTestProxy())
			} else if mode == "multi" {
				a = threeEgresses(a)
			}
			s := proxySched(t, newFakeEgressPool(), a)
			p, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o"), Execution{}, Eligibility{})
			require.NoError(t, err)
			first, _, err := s.ReserveAttempt(&p)
			require.NoError(t, err)
			require.NoError(t, FinalizeEgress(&p, first, EgressHint{}))
			prev := DispatchedEgress(&p)
			if mode == "direct" {
				require.Zero(t, prev)
			} else {
				require.EqualValues(t, 7, prev.ProxyID)
				require.EqualValues(t, a.Proxy.EgressSpec().Key(), prev.Key)
			}
			first.Handle.Release()
			next, _, err := s.ReservePrevious(&p)
			require.NoError(t, err)
			defer next.Handle.Release()
			if mode == "multi" {
				require.False(t, SamePreviousEgress(&p, prev, EgressHint{}), "RR would choose 8")
				require.EqualValues(t, 1, p.reserved.lease.acc.runtime.egressCursor.Load(), "no turn for an abandoned retry")
				return
			}
			require.True(t, SamePreviousEgress(&p, prev, EgressHint{}))
			require.Zero(t, testing.AllocsPerRun(1000, func() {
				if !SamePreviousEgress(&p, prev, EgressHint{}) {
					t.Fatal("changed line")
				}
			}))
			prev.Key[0] ^= 1
			require.False(t, SamePreviousEgress(&p, prev, EgressHint{}), "same ID, different spec")
		})
	}
}

func TestMultiEgressRR(t *testing.T) {
	a := threeEgresses(acc(1, egressTestTpl(), 1))
	cfg := testCfg()
	cfg.Egress = newFakeEgressPool()
	loader := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}})
	s := newSchedWithCfg(t, cfg, loader)
	reload := func(next *domain.Account) {
		loader.set(10, []*domain.Account{next})
		loader.set(20, []*domain.Account{next})
		require.NoError(t, s.reload(t.Context()))
		s.compileOnce()
	}
	const format = domain.FormatOpenAIChat
	pick := func(gid int64) int64 {
		t.Helper()
		sel, err := s.Select(gid, format, "gpt-4o")
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.NotNil(t, sel.ProxyID)
		return *sel.ProxyID
	}
	ids := []int64{pick(10)}
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(20, string(format), "gpt-4o"), Execution{}, Eligibility{})
	require.NoError(t, err)
	tmp, _, err := s.ReserveFirst(&plan, &FirstReservation{})
	require.NoError(t, err)
	require.True(t, NeedsEgressChoice(&plan))
	require.Nil(t, tmp.Egress)
	require.Nil(t, tmp.ProxyID)
	tmp.Handle.Release()
	plan.AbandonLastAttempt()
	require.False(t, NeedsEgressChoice(&plan))
	require.Error(t, FinalizeEgress(&plan, tmp, EgressHint{}))

	plan, err = s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(20, string(format), "gpt-4o"), Execution{}, Eligibility{})
	require.NoError(t, err)
	sel, _, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	require.Error(t, FinalizeEgress(&plan, tmp, EgressHint{}), "a different lease cannot spend this turn")
	require.NoError(t, FinalizeEgress(&plan, sel, EgressHint{}))
	require.False(t, NeedsEgressChoice(&plan))
	require.NoError(t, FinalizeEgress(&plan, sel, EgressHint{Hash: 2, Set: true}))
	require.Same(t, cfg.Egress.For(a.AdditionalProxies[0].EgressSpec()), sel.Egress)
	ids = append(ids, *sel.ProxyID)
	sel.Handle.Release()
	tmp, _, err = s.ReservePrevious(&plan)
	require.NoError(t, err)
	require.Nil(t, tmp.Egress)
	tmp.Handle.Release()
	plan.AbandonLastAttempt()
	reload(a)
	ids = append(ids, pick(10), pick(20))
	require.Equal(t, []int64{7, 8, 9, 7}, ids)

	alias := threeEgresses(acc(1, egressTestTpl(), 1))
	*alias.AdditionalProxies[0] = *alias.Proxy
	alias.AdditionalProxies[0].ID = 8
	reload(alias)
	require.Equal(t, []int64{7, 9, 7, 9}, []int64{pick(20), pick(10), pick(20), pick(10)})
	soft := func(hash uint64) int64 {
		t.Helper()
		sel := reserveEgress(t, s, format, "gpt-4o", Execution{HasAffinity: true, AffinityHash: hash})
		defer sel.Handle.Release()
		return *sel.ProxyID
	}
	require.EqualValues(t, 7, soft(1), "a live alias resolves to the first live representative")
	disabled := *alias
	disabled.Proxy = egressTestProxy()
	disabled.Proxy.Enabled = false
	reload(&disabled)
	require.EqualValues(t, 8, soft(0))
	require.EqualValues(t, 8, soft(1))
	require.EqualValues(t, 9, soft(2), "disabling the head must not renumber live slots")
}

func reserveEgress(t *testing.T, s *Scheduler, format domain.RequestFormat, model string, exec Execution) *Selection {
	t.Helper()
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(format), model), exec, Eligibility{})
	require.NoError(t, err)
	sel, _, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	require.NoError(t, FinalizeEgress(&plan, sel, EgressHint{}))
	return sel
}

func TestMultiEgressGroupMoveKeepsLease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to int64
		format   domain.RequestFormat
	}{
		{"remove-first", 1, 2, domain.FormatOpenAIChat},
		{"add-first", 2, 1, domain.FormatOpenAIChat},
		{"slot-remove-first", 1, 2, domain.FormatOpenAIResponses},
		{"slot-add-first", 2, 1, domain.FormatOpenAIResponses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := acc(1, egressTestTpl(), 1)
			model := "gpt-4o"
			if tc.format == domain.FormatOpenAIResponses {
				a, model = oauthAcc(1, 1), "m"
			}
			loader := newMemLoader(map[int64][]*domain.Account{tc.from: {threeEgresses(a)}})
			cfg := testCfg()
			cfg.Egress = newFakeEgressPool()
			s := newSchedWithCfg(t, cfg, loader)
			first, err := s.Select(tc.from, tc.format, model)
			require.NoError(t, err)
			require.EqualValues(t, 7, *first.ProxyID)
			old := s.View().static
			loader.set(tc.from, nil)
			loader.set(tc.to, []*domain.Account{a})
			s.InvalidateGroups([]int64{tc.from, tc.to})
			s.compileOnce()
			cur := s.View().static
			require.Equal(t, []int64{tc.to}, cur.byID[a.ID].static.Load().groupIDs)
			require.Equal(t, []int64{tc.from}, old.byID[a.ID].static.Load().groupIDs)
			if tc.format == domain.FormatOpenAIResponses {
				pool := cur.identityPools.Lookup(a.ID)
				require.Same(t, old.identityPools.Lookup(a.ID), pool)
				require.True(t, pool.Slot(0).Busy())
			}
			_, err = s.Select(tc.to, tc.format, model)
			require.ErrorIs(t, err, RejectBusy)
			first.Handle.Release()
			next, err := s.Select(tc.to, tc.format, model)
			require.NoError(t, err)
			defer next.Handle.Release()
			if tc.format == domain.FormatOpenAIResponses {
				require.Same(t, old.identityPools.Lookup(a.ID).Slot(0), handleOf(t, next).session)
			} else {
				require.EqualValues(t, 8, *next.ProxyID)
			}
		})
	}
}

func TestMultiEgressRRLeaseSnapshot(t *testing.T) {
	const chat = domain.FormatOpenAIChat
	a := threeEgresses(acc(1, egressTestTpl(), 1))
	cfg := testCfg()
	cfg.Egress = newFakeEgressPool()
	m := newMemLoader(map[int64][]*domain.Account{10: {a}})
	s := newSchedWithCfg(t, cfg, m)
	mid := cfg.Egress.For(a.AdditionalProxies[0].EgressSpec())
	exec := Execution{HasAffinity: true, AffinityHash: 1}
	plan, err := s.NewAttemptPlan(AttemptPlanIdentity{}, RouteRefFor(10, string(chat), "gpt-4o"), exec, Eligibility{})
	require.NoError(t, err)
	sel, _, err := s.ReserveFirst(&plan, &FirstReservation{})
	require.NoError(t, err)
	updated := threeEgresses(acc(1, egressTestTpl(), 1))
	updated.AdditionalProxies[0].Enabled = false
	m.set(10, []*domain.Account{updated})
	require.NoError(t, s.reload(t.Context()))
	s.compileOnce()
	require.NoError(t, FinalizeEgress(&plan, sel, EgressHint{}))
	require.Same(t, mid, sel.Egress)
	require.EqualValues(t, 8, *sel.ProxyID)
	sel.Handle.Release()
	next := reserveEgress(t, s, chat, "gpt-4o", exec)
	defer next.Handle.Release()
	require.EqualValues(t, 9, *next.ProxyID)
}

func TestMultiEgressRRExplicitAffinity(t *testing.T) {
	const resp = domain.FormatOpenAIResponses
	for _, a := range []*domain.Account{acc(1, tpl(1, resp, []string{"m"}), 2), bpsAcc(1, 2)} {
		s := proxySched(t, newFakeEgressPool(), threeEgresses(a))
		for _, tc := range []struct {
			exec Execution
			want int64
		}{
			{Execution{}, 7},
			{Execution{HasAffinity: true}, 7},
			{Execution{HasAffinity: true, AffinityHash: 5, Conversation: true}, 9},
			{Execution{}, 8},
		} {
			sel := reserveEgress(t, s, resp, "m", tc.exec)
			require.Equal(t, tc.want, *sel.ProxyID)
			sel.Handle.Release()
		}
	}
}

func TestMultiEgressReconcileSelection(t *testing.T) {
	for _, mutate := range []func(*domain.Account){
		func(a *domain.Account) { a.Proxy.Enabled = false },
		func(a *domain.Account) { a.Proxy = nil },
		func(a *domain.Account) { a.Proxy = &domain.Proxy{ID: 7, Enabled: true} },
	} {
		a := multiEgressAccount(t)
		mutate(a)
		pool := newFakeEgressPool()
		s := proxySched(t, pool, a)
		sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.NoError(t, err)
		require.Same(t, pool.For(proxySpec("http", "p9.example", 3128, "", "")), sel.Egress)
		require.Equal(t, new(int64(9)), sel.ProxyID, "审计 ID 必须来自实际可用的同一成员")
		sel.Handle.Release()
		probe, ok := s.ProbeAccount(1)
		require.True(t, ok)
		require.Equal(t, []int64{7, 8, 9}, probe.ProxyIDs(), "不能为投影实际出口而覆盖绑定顺序")
		first, ok := probe.FirstEnabledProxy()
		require.True(t, ok)
		require.Same(t, probe.AdditionalProxies[1], first, "唯一可用项必须与选号一致")
		allocs := testing.AllocsPerRun(100, func() {
			sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
			if err != nil {
				t.Fatal(err)
			}
			sel.Handle.Release()
		})
		require.Equal(t, 2.0, allocs, "与单出口 TestSelectAllocationBudget 相同")
	}
}

func TestMultiEgressReconcileInvalidBinding(t *testing.T) {
	for _, mutate := range []func(*domain.Account){
		func(a *domain.Account) { a.ProxyID, a.Proxy = nil, nil },
		func(a *domain.Account) { a.AdditionalProxyIDs[1] = 7 },
		func(a *domain.Account) { a.Proxy.Enabled = false; a.AdditionalProxies[1] = nil },
		func(a *domain.Account) { a.Proxy.Enabled = false; a.AdditionalProxies[1].ID = 10 },
		func(a *domain.Account) { a.Proxy = &domain.Proxy{ID: 7, Enabled: true}; a.AdditionalProxies[1] = nil },
		func(a *domain.Account) {
			a.Proxy = &domain.Proxy{ID: 7, Enabled: true}
			a.AdditionalProxyIDs, a.AdditionalProxies = nil, nil
		},
	} {
		a := multiEgressAccount(t)
		mutate(a)
		s := proxySched(t, newFakeEgressPool(), a)
		_, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.Error(t, err, "全部不可用或绑定损坏不得直连")
		_, _, err = buildSnapshots(map[int64][]*domain.Account{10: {a}}, nil, nil, nil)
		require.ErrorIs(t, err, ErrEgressNotWired)
	}
}

// TestSelectEgressAlwaysResolved 钉住装配面（spec §9.2「装配」行）：
// `Selection.Egress` **恒非 nil**，未绑定 = `Pool.Direct()` 的**同一个指针**，
// 绑定 = 该规格在池里的 client（摘要相等即同一条线）。
func TestSelectEgressAlwaysResolved(t *testing.T) {
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})

	t.Run("未绑定 ⇒ Direct 同指针", func(t *testing.T) {
		pool := newFakeEgressPool()
		s := proxySched(t, pool, acc(1, tplA, 4))
		sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.NotNil(t, sel.Egress, "Egress 恒非 nil（热路径不写 nil 判断）")
		require.Same(t, pool.Direct(), sel.Egress, "未绑定必须复用直连单例（同指针）")
		require.Equal(t, egressapi.Spec{}, sel.Egress.Spec, "直连 = 零值 Spec")
	})

	t.Run("绑定 ⇒ 池内该规格的 client", func(t *testing.T) {
		pool := newFakeEgressPool()
		px := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeSOCKS5, Host: "10.1.2.3", Port: 1080,
			Username: "u", Password: "p", Enabled: true}
		s := proxySched(t, pool, proxyAcc(t, 1, tplA, px))
		sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.NotNil(t, sel.Egress)
		require.NotSame(t, pool.Direct(), sel.Egress)
		require.Equal(t, proxySpec("socks5", "10.1.2.3", 1080, "u", "p").Key(), sel.Egress.Spec.Key(),
			"绑定的出口摘要必须与装载展开的规格一致")
		require.Same(t, pool.For(proxySpec("socks5", "10.1.2.3", 1080, "u", "p")), sel.Egress,
			"同一规格必须命中池里同一个 client（连接池跨快照保留）")
		require.Equal(t, 1, pool.Size())
	})
}

// TestSelectSkipsUnroutableProxy 钉住「决策一位」（spec §4.7/§9.2「决策一位」行）：
// 代理禁用或绑定缺失 ⇒ Routable=false ⇒ 不入选。两条不可用路径都不在热路径
// 分原因——原因只用于日志/回显。
func TestSelectSkipsUnroutableProxy(t *testing.T) {
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})

	t.Run("绑定但代理禁用", func(t *testing.T) {
		pool := newFakeEgressPool()
		px := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeSOCKS5, Host: "10.1.2.3", Port: 1080, Enabled: false}
		s := proxySched(t, pool, proxyAcc(t, 1, tplA, px))
		_, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.Error(t, err, "禁用的代理 ⇒ 账号不可派发")
		// 决策位定型正确（快照层面直读，避免只凭 Select 的报错类型推断）。
		av := s.view.Load().static.byID[1].static.Load()
		require.False(t, av.routable)
		require.Equal(t, int64(7), *av.acc.ProxyID, "绑定关系仍在（只是不可用）")
	})

	t.Run("绑定但代理缺失", func(t *testing.T) {
		pool := newFakeEgressPool()
		a := acc(1, tplA, 4)
		proxyID := int64(9)
		a.ProxyID = &proxyID // 绑定了，但 Proxy 未展开（已软删/不存在）
		s := proxySched(t, pool, a)
		_, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.Error(t, err, "绑定缺失 ⇒ fail-closed（spec L8）")
		av := s.view.Load().static.byID[1].static.Load()
		require.False(t, av.routable)
		require.Nil(t, av.acc.Proxy)
		require.Same(t, pool.Direct(), av.egress, "不可用也要有出口指针（恒非 nil，指向直连）")
	})

	t.Run("禁用账号 + 直连同样不入选", func(t *testing.T) {
		pool := newFakeEgressPool()
		a := acc(1, tplA, 4)
		a.Enabled = false
		s := proxySched(t, pool, a)
		_, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.Error(t, err)
	})
}

// TestProxyRoutesToUsableProxy 正向对照：绑定可用的代理时账号**必须**入选，
// 否则上面那些"不入选"的断言可能只是因为整个路由没编译出来。
func TestProxyRoutesToUsableProxy(t *testing.T) {
	pool := newFakeEgressPool()
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})
	px := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeHTTP, Host: "10.1.2.3", Port: 3128, Enabled: true}
	s := proxySched(t, pool, proxyAcc(t, 1, tplA, px))
	sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.NoError(t, err)
	defer sel.Handle.Release()
	require.Equal(t, int64(1), sel.AccountID)
	require.True(t, s.view.Load().static.byID[1].static.Load().routable)
}

// TestProxyPlanKeySensitivity 钉住键的两个出口相关性：
//
//	① 改绑定（换线/解绑）⇒ planKey 必变（proxyDigest，在途计划作废重编译）；
//	② 代理 enabled 翻转（**不碰任何账号字段**）⇒ planKey 必变（routable 位）
//	   —— 这是 K 与 proxyDigest 之外的**第三个**变化源：规格摘要一模一样，
//	   只有"能不能用"变了。
func TestProxyPlanKeySensitivity(t *testing.T) {
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})
	pxA := &domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "10.0.0.1", Port: 1080, Enabled: true}
	pxB := &domain.Proxy{ID: 2, Scheme: domain.ProxySchemeSOCKS5, Host: "10.0.0.2", Port: 1080, Enabled: true}

	keyOf := func(a *domain.Account) planKey {
		return planKeyOf(newSnapshotStatic(*a, tplA, nil, fixtureEgress(t, newFakeEgressPool(), a), nil))
	}

	boundA := keyOf(proxyAcc(t, 1, tplA, pxA))
	require.NotEqual(t, keyOf(acc(1, tplA, 4)), boundA, "① 绑定 vs 直连：摘要不同 ⇒ 键必变")
	require.NotEqual(t, boundA, keyOf(proxyAcc(t, 1, tplA, pxB)), "① 换代理：摘要不同 ⇒ 键必变")

	// ② 同一份规格、只翻 enabled：摘要不变，routable 位必须让键变。
	pxADisabled := *pxA
	pxADisabled.Enabled = false
	disabledKey := keyOf(proxyAcc(t, 1, tplA, &pxADisabled))
	require.NotEqual(t, boundA, disabledKey, "② 代理 enabled 翻转必须换计划（routable 位）")
	require.Equal(t, boundA.proxyDigest, disabledKey.proxyDigest, "规格摘要本身没变——变的只有可用性")
	require.True(t, boundA.flags.has(planKeyRoutable))
	require.False(t, disabledKey.flags.has(planKeyRoutable))

	// ③ 反向：不碰代理、不碰账号的两次派生必须键相等（否则上面的敏感性是噪声）。
	require.Equal(t, boundA, keyOf(proxyAcc(t, 1, tplA, &domain.Proxy{
		ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "10.0.0.1", Port: 1080, Enabled: true})))

	// ④ 改绑定后**在途计划失效**（spec §4.7）：同一账号从 A 换到 B，键不等 ⇒
	// 预留谓词 fact.planKey != c.PlanKey ⇒ 计划被重编译。
	s := proxySched(t, newFakeEgressPool(), proxyAcc(t, 1, tplA, pxA))
	require.NoError(t, s.InvalidateAllSync()) // 同内容重载 ⇒ 键判等
	sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.NoError(t, err)
	sel.Handle.Release()
}

// TestReloadSkipsSnapshotWhenEgressUnwired 钉住装配违例（spec §4.7「装配缺失」）：
// 有账号绑定代理而池未注入 ⇒ 装载期 error，且**保留旧快照**（不发布半成品、
// 更不静默按直连出栈）。
func TestReloadSkipsSnapshotWhenEgressUnwired(t *testing.T) {
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})
	plain := acc(1, tplA, 4)
	m := newMemLoader(map[int64][]*domain.Account{10: {plain}})
	// testCfg() **不注入** Egress ⇒ Config.Egress == nil（原先的夹具前提正相反：
	// 那时 New 会补一个空底座池，靠一个布尔记住"外部没注入"）。现在"没注入"直接
	// 体现在字段本身。
	s := newSchedWithCfg(t, testCfg(), m)
	require.Nil(t, s.cfg.Egress, "fixture 前提：端口未注入")
	before := s.view.Load()
	require.NotNil(t, before)

	// 把数据源换成"绑定代理"的账号：装配没跟上来 ⇒ reload 必须报装配违例。
	px := &domain.Proxy{ID: 3, Scheme: domain.ProxySchemeSOCKS5, Host: "10.0.0.3", Port: 1080, Enabled: true}
	m.set(10, []*domain.Account{proxyAcc(t, 1, tplA, px)})
	err := s.reload(context.Background())
	require.ErrorIs(t, err, ErrEgressNotWired)
	require.Same(t, before, s.view.Load(), "装配违例必须保留旧快照（不发布半成品）")
	require.False(t, s.reloadRequired, "装配违例不是暂时故障，不置粘性重试")

	// 注入端口后同一份数据源即可装载（违例消失）。测试内直接补装配：等价于
	// main 在 New 时就把池传进 Config。
	s.cfg.Egress = newFakeEgressPool()
	require.NoError(t, s.reload(context.Background()))
	require.Equal(t, 1, s.cfg.Egress.Size(), "绑定可用的账号要让池里出现该规格")
}

// TestReloadPrunesUnreferencedEgress 钉住 spec §8 失效矩阵的回收动作：改绑/解绑
// 后的全量重载必须把不再被引用的规格 client 关闭并移除（池不随历史增长）。
func TestReloadPrunesUnreferencedEgress(t *testing.T) {
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})
	pxA := &domain.Proxy{ID: 1, Scheme: domain.ProxySchemeSOCKS5, Host: "10.0.0.1", Port: 1080, Enabled: true}
	pxB := &domain.Proxy{ID: 2, Scheme: domain.ProxySchemeHTTP, Host: "10.0.0.2", Port: 3128, Enabled: true}
	pool := newFakeEgressPool()
	m := newMemLoader(map[int64][]*domain.Account{10: {proxyAcc(t, 1, tplA, pxA)}})
	cfg := testCfg()
	cfg.Egress = pool
	s := newSchedWithCfg(t, cfg, m)
	require.Equal(t, 1, pool.Size(), "绑定 A ⇒ 池里一条规格")

	// 换绑 A → B：旧规格（A）不再被引用 ⇒ 关闭并移除。
	// reload 只 stage；发布要等编译道（compileOnce）——断言读的是发布后的视图。
	m.set(10, []*domain.Account{proxyAcc(t, 1, tplA, pxB)})
	require.NoError(t, s.reload(context.Background()))
	s.compileOnce()
	require.Equal(t, 1, pool.Size())
	require.Same(t, pool.For(specOfDomain(pxB)), s.view.Load().static.byID[1].static.Load().egress,
		"换绑后叶子必须指向 B 的 client")
	require.NotSame(t, pool.For(specOfDomain(pxA)), s.view.Load().static.byID[1].static.Load().egress)

	// 解绑回直连：B 也回收，注册表清空（直连不占条目）。
	m.set(10, []*domain.Account{acc(1, tplA, 4)})
	require.NoError(t, s.reload(context.Background()))
	s.compileOnce()
	require.Equal(t, 0, pool.Size(), "解绑后不再有活跃规格 ⇒ 池清空")
	require.Same(t, pool.Direct(), s.view.Load().static.byID[1].static.Load().egress)
}

// TestEgressHotPathIsFieldRead 把 G5「零开销」的可读部分钉在测试里：Selection 的
// 出口只来自快照字段的一次读——同一份池、两次选号拿到**同一个指针**（没有 per-call
// For/建 client），且 `Selection.Egress.HTTP()` 是池里那个 client 的 HTTP。
func TestEgressHotPathIsFieldRead(t *testing.T) {
	tplA := tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"})
	px := &domain.Proxy{ID: 1, Scheme: domain.ProxySchemeHTTPS, Host: "10.0.0.1", Port: 8443, Enabled: true}
	pool := newFakeEgressPool()
	s := proxySched(t, pool, proxyAcc(t, 1, tplA, px))
	sizeBefore := pool.Size()

	for range 5 {
		sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
		require.NoError(t, err)
		require.Same(t, pool.For(specOfDomain(px)), sel.Egress)
		require.NotNil(t, sel.Egress.HTTP())
		sel.Handle.Release()
	}
	require.Equal(t, sizeBefore, pool.Size(), "选号不得建新 client（热路径零池操作）")
}

// memLoaderSet 是 memLoader 的测试辅助：替换某组账号（不新增导出面）。
func (m *memLoader) set(gid int64, accs []*domain.Account) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.byGroup[gid] = accs
}
