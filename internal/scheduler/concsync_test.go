// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

// --- 账号并发份额+借用测试（spec conc-share-borrow-account §3 表格 A1-A8；
// A8 = -race 门禁本身，全家族在 race 下跑） ---
//
// 测试基座：miniredis + redisx.Open（dogfood 全仓唯一构造点纪律）；复用同包
// newTestScheduler/tpl/acc 装配调度器。等待一律 require.Eventually 轮询谓词或
// 同步 tick 直调（同包私有方法），零 sleep。视图陈旧边界不靠真实时钟推进——
// 手工构建/老化 clusterView（at 直接置过去），字段陈旧用回填 ts 直写 HASH，
// 全部确定性。

// fixedN 固定 N 的 InstancesProvider 测试桩。
type fixedN int

func (f fixedN) ClusterInstances() int { return int(f) }

// varN 可变 N 的 InstancesProvider 测试桩（N 动态变化场景）。
type varN struct{ v atomic.Int32 }

func (d *varN) ClusterInstances() int { return int(d.v.Load()) }

// newConcTestRedis miniredis 基座（proxy/concsync_test.go 同款）。
func newConcTestRedis(t testing.TB) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })
	return mr, c
}

// concChatAcc 组 10 内 chat 格式 "gpt-4o" 模型的账号快捷构造。
func concChatAcc(id, maxConc int) *domain.Account {
	return acc(int64(id), tpl(1, domain.FormatOpenAIChat, []string{"gpt-4o"}), maxConc)
}

// concSelect 组 10 的选号快捷入口。
func concSelect(s *Scheduler) (*Selection, error) {
	return s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
}

// concSetCur 直写账号在途计数（模拟在途，绕开 Select）。
func concSetCur(s *Scheduler, accID int64, v int64) {
	s.View().ByID()[accID].capacity.concurrency.Store(v)
}

// concCur 读账号在途计数。
func concCur(s *Scheduler, accID int64) int64 {
	return s.View().ByID()[accID].capacity.concurrency.Load()
}

// releaseByID 直接按账号 ID 归还在途计数（对称于 concSetCur 的"绕开 Select"
// 直写——供测试直接摆布计数用）。生产路径一律走 Selection.Release：
// 经 leaseToken 精确归还且幂等。
func releaseByID(s *Scheduler, accID int64) {
	v := s.view.Load()
	if v == nil || v.StaticView() == nil {
		return
	}
	if a, ok := v.Account(accID); ok {
		a.capacity.concurrency.Add(-1)
	}
}

// A1 结构短路：N=1 时 share=limit → 超份额分支数学上不可达，Select/Release
// 全路径零 Redis 命令（含视图在场时——判定是纯内存读）。worker 在场但未启动。
func TestAccConcN1StructuralShortCircuit(t *testing.T) {
	mr, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4)})
	s.SetInstancesProvider(fixedN(1))
	NewConcSyncWorker(s, c, "inst-a", nil) // 构造零副作用（未启动）

	base := mr.CommandCount()
	for range 4 { // 占满限额 4：share=limit，全部 fast-path
		sel, err := concSelect(s)
		require.NoError(t, err)
		require.Equal(t, int64(1), sel.AccountID)
	}
	_, err := concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "N=1 第 5 笔超限拒绝（与 main 分支同点）")

	// 视图在场（新鲜）：判定走内存读，超份额分支依旧数学不可达、同点拒绝
	s.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{
		{ID: 1}: {total: 4, selfLast: 4, at: time.Now()},
	}})
	_, err = concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "N=1 视图路径同样同点拒绝")

	for range 4 {
		releaseByID(s, 1)
	}
	require.Zero(t, concCur(s, 1), "Release 净零")
	require.Zero(t, mr.CommandCount()-base, "Select/Release 全路径零 Redis 命令（公理 2 钉死）")
}

func TestAdmissionConcAccountRemoteHeadroom(t *testing.T) {
	mr, c := newConcTestRedis(t)
	a := newTestScheduler(t, []*domain.Account{concChatAcc(1, 6)})
	b := newTestScheduler(t, []*domain.Account{concChatAcc(1, 6), concChatAcc(2, 6)})
	a.SetInstancesProvider(fixedN(2))
	b.SetInstancesProvider(fixedN(2))
	wa, wb := NewConcSyncWorker(a, c, "a", nil), NewConcSyncWorker(b, c, "b", nil)
	concSetCur(a, 1, 3)
	concSetCur(b, 1, 3)
	concSetCur(b, 2, 6)
	tick := func() { wa.tick(t.Context()); wb.tick(t.Context()) }
	tick()
	q := admission.New(4)
	watch := func(id int64) *admission.Ticket {
		ticket := q.Begin(7, 7, 0, 0, 0)
		require.NotNil(t, ticket)
		ticket.Watch(admission.Target{ID: id, Limit: 6, Signal: &reuseByID(b, id).capacity.availability.Signal})
		t.Cleanup(func() { ticket.Close() })
		return ticket
	}
	one, two, three, other := watch(1), watch(1), watch(1), watch(2)
	concSetCur(a, 1, 2)
	tick()
	_, err := concSelect(b)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "remote 2 + local 4 == 6, strictly refused")
	select {
	case <-one.Ready():
		t.Fatal("remote decline did not yet open a borrow")
	default:
	}
	concSetCur(a, 1, 0)
	tick()
	for _, ticket := range []*admission.Ticket{one, two} {
		signal := ticket.Close().Signal
		require.NotNil(t, signal)
		sel, err := concSelect(b)
		require.NoError(t, err, "wake after remote zero must see the new view")
		require.Equal(t, int64(1), sel.AccountID)
		signal.Settled()
	}
	wb.tick(t.Context())
	require.Nil(t, three.Close().Signal, "no excess or duplicate notifications")
	require.Nil(t, other.Close().Signal, "no cross-account wake")
	base := mr.CommandCount()
	wa.tick(t.Context())
	_, err = concSelect(b)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "0 + 6 == 6, fresh strict boundary")
	require.Equal(t, base, mr.CommandCount(), "idle sender and reservation do not touch Redis")
}

func setConcAccountLimit(t *testing.T, s *Scheduler, limit int) {
	t.Helper()
	loader := s.Loader().(*memLoader)
	loader.mu.Lock()
	loader.byGroup[10][0].MaxConcurrency = limit
	loader.mu.Unlock()
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
}

func watchBusyAccount(t *testing.T, s *Scheduler) *admission.Ticket {
	t.Helper()
	ticket := admissionTicket(t)
	armBusyAccount(t, s, ticket)
	return ticket
}

func armBusyAccount(t *testing.T, s *Scheduler, ticket *admission.Ticket) {
	t.Helper()
	check := func() {
		plan := bindStalePlan(t, s, RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o"), "wake")
		first := FirstReservation{Watch: ticket}
		_, _, err := s.ReserveFirst(&plan, &first)
		require.ErrorIs(t, err, api.ErrAttemptsExhausted)
		require.True(t, first.Busy && ticket.Armed())
	}
	check()
	ticket.Recheck()
	check()
}

// No second tick: the same report applies to both the receiving limit and
// the live instance count, including when a grant predates either change.
func TestAdmissionConcAccountLiveBudget(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		limit, next, held       int
		n, nextN                int32
		remote                  int64
		earlyGrant, takeOpening bool
	}{
		{"LowerLimit", 9, 8, 4, 2, 2, 4, false, true},
		{"SameLimit", 9, 9, 4, 2, 2, 4, false, true},
		{"Join", 7, 7, 7, 1, 2, 0, false, false},
		{"JoinAfterGrant", 7, 7, 7, 1, 2, 0, true, false},
		{"Leave", 7, 7, 7, 2, 1, 0, false, false},
		{"RaiseLimit", 7, 8, 7, 2, 2, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newConcTestRedis(t)
			s := newTestScheduler(t, []*domain.Account{concChatAcc(1, tc.limit)})
			n := new(varN)
			n.v.Store(tc.n)
			s.SetInstancesProvider(n)
			var held []*Selection
			take := func() {
				sel, err := concSelect(s)
				require.NoError(t, err)
				held = append(held, sel)
				t.Cleanup(sel.Handle.Release)
			}
			for range tc.held {
				take()
			}
			require.NoError(t, c.HSet(t.Context(), concAccountPrefix+"1", "b", strconv.FormatInt(tc.remote, 10)+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
			NewConcSyncWorker(s, c, "a", nil).tick(t.Context())
			view := s.concView.Load()
			require.NotNil(t, view)
			row := view.accounts[admission.ResourceKey{ID: 1}]
			require.EqualValues(t, tc.held, row.selfLast)
			require.Equal(t, tc.remote, row.total-row.selfLast)
			one, two := watchBusyAccount(t, s), watchBusyAccount(t, s)
			signal := &reuseByID(s, 1).capacity.availability.Signal
			retry := func(grant *admission.Signal, busy bool) {
				require.Same(t, signal, grant, "an available return did not wake its waiter")
				plan := bindStalePlan(t, s, RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o"), "retry")
				first := FirstReservation{Grant: grant}
				sel, _, err := s.ReserveFirst(&plan, &first)
				require.Nil(t, first.Grant)
				require.Equal(t, busy, first.Busy)
				if busy {
					require.ErrorIs(t, err, api.ErrAttemptsExhausted)
					require.Nil(t, sel)
					return
				}
				require.NoError(t, err)
				held = append(held, sel)
				t.Cleanup(sel.Handle.Release)
			}
			var grant *admission.Signal
			if tc.earlyGrant {
				held[0].Handle.Release()
				grant = one.Close().Signal
				require.Same(t, signal, grant)
			}
			n.v.Store(tc.nextN)
			if tc.limit != tc.next {
				setConcAccountLimit(t, s, tc.next)
			}
			if !tc.earlyGrant {
				held[0].Handle.Release()
				if tc.n < tc.nextN {
					_, err := concSelect(s)
					require.ErrorIs(t, err, api.ErrAttemptsExhausted)
					require.False(t, one.Won(signal), "six in use is still full after join")
					held[1].Handle.Release()
				}
				grant = one.Close().Signal
			}
			if tc.takeOpening {
				take() // ordinary request took the offered position
			}
			busy := tc.earlyGrant || tc.takeOpening
			retry(grant, busy)
			require.Same(t, view, s.concView.Load())
			require.Less(t, time.Since(row.at), concViewStale)
			select {
			case <-two.Ready():
				two.Close()
				t.Fatal("a full account reissued a grant without a new opening")
			default:
			}
			if busy {
				held[1].Handle.Release()
				retry(two.Close().Signal, false)
			} else {
				require.Zero(t, two.Close())
			}
			require.False(t, signal.Pending())
			for _, sel := range held {
				sel.Handle.Release()
			}
			require.Zero(t, concCur(s, 1))
		})
	}
}

func TestAdmissionConcAccountGrantDuringPublication(t *testing.T) {
	_, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 7)})
	s.SetInstancesProvider(fixedN(2))
	w := NewConcSyncWorker(s, c, "a", nil)
	var held [6]*Selection
	for i := range held {
		sel, err := concSelect(s)
		require.NoError(t, err)
		held[i] = sel
		t.Cleanup(sel.Handle.Release)
	}
	w.tick(t.Context()) // remote 0: six fit
	prev := s.concView.Load()
	one, two := watchBusyAccount(t, s), watchBusyAccount(t, s)
	held[0].Handle.Release()
	grant := one.Close().Signal
	require.NotNil(t, grant)
	// Pause between the worker's Store and per-account reconciliation.
	// The grant already retries against the new row: remote 1, only five fit.
	view := &clusterView{accounts: map[admission.ResourceKey]concSnap{{ID: 1}: {total: 6, selfLast: 5, at: time.Now()}}}
	s.concView.Store(view)
	plan := bindStalePlan(t, s, RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o"), "publication")
	first := FirstReservation{Grant: grant}
	_, _, err := s.ReserveFirst(&plan, &first)
	require.ErrorIs(t, err, RejectBusy)
	require.Nil(t, first.Grant)
	w.reconcileAccounts(prev, view)
	require.False(t, two.Won(grant), "old report leaked a hint after the new one was published")
	held[1].Handle.Release()
	require.Same(t, grant, two.Close().Signal)
	grant.Settled()
	require.False(t, grant.Pending())
}

type sampledN struct {
	varN
	afterRead func()
}

func (n *sampledN) ClusterInstances() int {
	v := n.varN.ClusterInstances()
	if n.afterRead != nil {
		n.afterRead()
	}
	return v
}

func TestAdmissionConcAccountGrantAcrossRelease(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int32
		duringMiss    bool
	}{
		{"LeaveDuringMiss", 2, 1, true},
		{"JoinDuringMiss", 1, 2, true},
		{"LeaveAfterMiss", 2, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newConcTestRedis(t)
			s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 7)})
			n := new(sampledN)
			n.v.Store(1)
			s.SetInstancesProvider(n)
			var held [7]*Selection
			take := func() *Selection {
				sel, err := concSelect(s)
				require.NoError(t, err)
				t.Cleanup(sel.Handle.Release)
				return sel
			}
			for i := range held {
				held[i] = take()
			}
			NewConcSyncWorker(s, c, "a", nil).tick(t.Context())
			view := s.concView.Load()
			require.NotNil(t, view)
			row := view.accounts[admission.ResourceKey{ID: 1}]
			require.EqualValues(t, 7, row.selfLast)
			require.Equal(t, row.selfLast, row.total)
			q := admission.New(3)
			watch := func() *admission.Ticket {
				w := q.Begin(1, 1, 0, 0, 10)
				require.NotNil(t, w)
				armBusyAccount(t, s, w)
				return w
			}
			one, two, last := watch(), watch(), watch()
			held[0].Handle.Release()
			grant := one.Close().Signal
			require.Same(t, &reuseByID(s, 1).capacity.availability.Signal, grant)
			held[0] = take() // Ordinary acquisition takes the advertised slot.
			release := func() {
				n.v.Store(tc.after)
				held[1].Handle.Release()
			}
			route := RouteRefFor(10, string(domain.FormatOpenAIChat), "gpt-4o")
			plan := bindStalePlan(t, s, route, "lost")
			first := FirstReservation{Grant: grant}
			n.v.Store(tc.before)
			if tc.duringMiss {
				reads := 0
				n.afterRead = func() {
					reads++
					if reads != 2 { // First sample: reserveOnView; second: Missed.
						return
					}
					n.afterRead = nil
					done := make(chan struct{})
					go func() { release(); close(done) }()
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Fatal("release blocked behind the live instance read")
					}
				}
			}
			sel, _, err := s.ReserveFirst(&plan, &first)
			require.ErrorIs(t, err, RejectBusy)
			require.Nil(t, sel)
			require.True(t, first.Busy)
			require.Nil(t, first.Grant)
			if !tc.duringMiss {
				require.False(t, two.Won(grant))
				release()
			}
			require.EqualValues(t, 6, concCur(s, 1))
			require.Same(t, view, s.concView.Load())
			require.Less(t, time.Since(row.at), concViewStale)
			require.Equal(t, tc.after == 1, two.Won(grant), "stale instance count crossed a completed release")
			if tc.after == 2 {
				held[2].Handle.Release() // The sixth slot is the last usable one.
			}
			first = FirstReservation{Grant: two.Close().Signal}
			require.Same(t, grant, first.Grant)
			plan = bindStalePlan(t, s, route, "next")
			sel, _, err = s.ReserveFirst(&plan, &first)
			require.NoError(t, err)
			require.Nil(t, first.Grant)
			require.Zero(t, last.Close(), "only one usable slot opened")
			require.False(t, grant.Pending())
			waiting, bytes := q.Depth()
			require.Zero(t, waiting)
			require.Zero(t, bytes)
			sel.Handle.Release()
			for _, h := range held {
				h.Handle.Release()
			}
			require.Zero(t, concCur(s, 1))
		})
	}
}

func TestAdmissionConcAccountReceiver(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		oldN, n                        fixedN
		before, after                  string
		local, oldLimit, limit, opened int
	}{
		{"2_to_1", 2, 1, "4", "0", 4, 8, 8, 4},
		{"3_to_2", 3, 2, "5", "4", 2, 8, 8, 2},
		{"same_remote", 3, 2, "5", "5", 2, 8, 8, 2},
		{"occupied", 3, 2, "5", "5", 3, 8, 8, 1},
		{"limit_only", 2, 2, "4", "4", 4, 8, 10, 1},
		{"join_before_wait", 1, 2, "4", "0", 4, 8, 8, 3},
		{"lower_before_wait", 2, 2, "4", "0", 4, 16, 8, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newConcTestRedis(t)
			s := newTestScheduler(t, []*domain.Account{concChatAcc(1, tc.oldLimit)})
			s.SetInstancesProvider(tc.oldN)
			w := NewConcSyncWorker(s, c, "a", nil)
			remote := func(n string) {
				require.NoError(t, c.HSet(t.Context(), concAccountPrefix+"1", "b", n+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
			}
			for range tc.local {
				sel, err := concSelect(s)
				require.NoError(t, err)
				t.Cleanup(sel.Handle.Release)
			}
			remote(tc.before)
			w.tick(t.Context())
			prev := s.concView.Load()
			apply := func() {
				s.SetInstancesProvider(tc.n)
				if tc.limit != tc.oldLimit {
					setConcAccountLimit(t, s, tc.limit)
				}
			}
			// A restrictive live policy can block before the report refreshes.
			early := tc.oldN < tc.n || tc.oldLimit > tc.limit
			if early {
				apply()
			}
			_, err := concSelect(s)
			require.ErrorIs(t, err, api.ErrAttemptsExhausted)
			signal := &reuseByID(s, 1).capacity.availability.Signal
			var tickets []*admission.Ticket
			for range tc.opened + 1 {
				ticket := admissionTicket(t)
				ticket.Watch(admission.Target{ID: 1, Limit: 8, Signal: signal})
				tickets = append(tickets, ticket)
			}
			if !early {
				apply()
			}
			remote(tc.after)
			failed, cancel := context.WithCancel(t.Context())
			cancel()
			w.tick(failed)
			require.Same(t, prev, s.concView.Load())
			select {
			case <-tickets[0].Ready():
				t.Fatal("failed publication signaled")
			default:
			}
			w.tick(t.Context())
			for _, ticket := range tickets[:tc.opened] {
				require.Same(t, signal, ticket.Close().Signal)
			}
			w.tick(t.Context()) // same headroom, local leases still held
			require.Nil(t, tickets[tc.opened].Close().Signal, "excess or repeated hint")
			for range tc.opened {
				sel, err := concSelect(s)
				require.NoError(t, err)
				signal.Settled()
				t.Cleanup(sel.Handle.Release)
			}
			_, err = concSelect(s)
			require.ErrorIs(t, err, api.ErrAttemptsExhausted)
		})
	}
}

type onAccConcPipeline func()

func (f onAccConcPipeline) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (f onAccConcPipeline) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (f onAccConcPipeline) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		f()
		return next(ctx, cmds)
	}
}

func TestAdmissionConcAccountWake(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initial, blocked int
		remote           string
	}{
		{"lower_then_shrink", 16, 8, "4"},
		{"same_endpoints", 8, 4, "0"},
		{"first_publication", 4, 4, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newConcTestRedis(t)
			s := newTestScheduler(t, []*domain.Account{concChatAcc(1, tc.initial)})
			s.SetInstancesProvider(fixedN(2))
			w := NewConcSyncWorker(s, c, "a", nil)
			remote := func(n string) {
				require.NoError(t, c.HSet(t.Context(), concAccountPrefix+"1", "b", n+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
			}
			for range 4 {
				sel, err := concSelect(s)
				require.NoError(t, err)
				t.Cleanup(sel.Handle.Release)
			}
			remote(tc.remote)
			if tc.name != "first_publication" {
				w.tick(t.Context())
			}
			setConcAccountLimit(t, s, tc.blocked)
			_, err := concSelect(s)
			require.ErrorIs(t, err, api.ErrAttemptsExhausted)
			signal := &reuseByID(s, 1).capacity.availability.Signal
			ticket := watchBusyAccount(t, s)
			if tc.name == "lower_then_shrink" {
				s.SetInstancesProvider(fixedN(1))
				remote("0")
			}
			prev := s.concView.Load()
			failed, cancel := context.WithCancel(t.Context())
			cancel()
			w.tick(failed)
			require.Same(t, prev, s.concView.Load())
			require.EqualValues(t, 1, w.errs.Load())
			select {
			case <-ticket.Ready():
				t.Fatal("failed publication signaled")
			default:
			}
			switch tc.name {
			case "same_endpoints":
				setConcAccountLimit(t, s, 8) // back to C8 before collection
			case "first_publication":
				c.AddHook(onAccConcPipeline(func() { setConcAccountLimit(t, s, 8) }))
			}
			w.tick(t.Context())
			require.Zero(t, w.errs.Load())
			require.Same(t, signal, ticket.Close().Signal)
			require.EqualValues(t, 4, concCur(s, 1))
			sel, err := concSelect(s)
			require.NoError(t, err)
			signal.Settled()
			sel.Handle.Release()
		})
	}
	t.Run("omitted_after_zero", func(t *testing.T) { testAccountReactivated(t, true, 4) })
}

func TestAdmissionConcAccountReactivatedDuringZero(t *testing.T) {
	testAccountReactivated(t, false, 1)
}

func TestAdmissionConcAccountReactivatedAfterZero(t *testing.T) {
	testAccountReactivated(t, true, 1)
}

func testAccountReactivated(t *testing.T, afterZero bool, remote int64) {
	mr, c := newConcTestRedis(t)
	a := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4)})
	accounts := []*domain.Account{concChatAcc(1, 4)}
	if afterZero {
		accounts = append(accounts, concChatAcc(2, 1))
	}
	b := newTestScheduler(t, accounts)
	a.SetInstancesProvider(fixedN(2))
	b.SetInstancesProvider(fixedN(2))
	wa, wb := NewConcSyncWorker(a, c, "a", nil), NewConcSyncWorker(b, c, "b", nil)
	concSetCur(a, 1, remote)
	concSetCur(b, 1, 1)
	if afterZero {
		concSetCur(b, 2, 1) // Y stays active but cannot serve another reservation.
	}
	wa.tick(t.Context())
	wb.tick(t.Context())
	concSetCur(b, 1, 0)
	remoteZero := func() {
		concSetCur(a, 1, 0)
		a.SetInstancesProvider(fixedN(1)) // a scale-down does not suppress the final report
		wa.tick(t.Context())
	}
	if afterZero {
		wb.tick(t.Context())
		last := b.concView.Load().accounts[admission.ResourceKey{ID: 1}]
		require.Zero(t, last.selfLast)
		require.Equal(t, remote, last.total)
	} else {
		remoteZero()
	}
	local := 2
	if remote == 4 {
		setConcAccountLimit(t, b, 8)
		local = 4
	}
	var ticket *admission.Ticket
	signal := &reuseByID(b, 1).capacity.availability.Signal
	c.AddHook(onAccConcPipeline(func() {
		if ticket != nil {
			return
		}
		for range local {
			holder, err := concSelect(b)
			require.NoError(t, err)
			require.Equal(t, int64(1), holder.AccountID)
			t.Cleanup(holder.Handle.Release)
		}
		_, err := concSelect(b)
		require.ErrorIs(t, err, api.ErrAttemptsExhausted)
		ticket = watchBusyAccount(t, b)
	}))
	base := mr.CommandCount()
	wb.tick(t.Context())
	require.NotNil(t, ticket)
	if afterZero {
		require.Equal(t, 3, mr.CommandCount()-base, "only Y reported; no replay of X's zero")
		require.NotContains(t, b.concView.Load().accounts, admission.ResourceKey{ID: 1})
	}
	require.Same(t, signal, ticket.Close().Signal)
	if afterZero && remote == 1 {
		remoteZero()
		wb.tick(t.Context())
	}
	sel, err := concSelect(b)
	require.NoError(t, err)
	signal.Settled()
	sel.Handle.Release()
}

func TestAdmissionConcAccountReleaseBudget(t *testing.T) {
	_, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4)})
	w := NewConcSyncWorker(s, c, "a", nil)
	var held []*Selection
	for range 4 {
		sel, err := concSelect(s)
		require.NoError(t, err)
		held = append(held, sel)
		t.Cleanup(sel.Handle.Release)
	}
	w.tick(t.Context())
	a, b := watchBusyAccount(t, s), watchBusyAccount(t, s)
	held[0].Handle.Release()
	select {
	case <-a.Ready():
	default:
		t.Fatal("first release did not wake the head")
	}
	first := a.Close().Signal
	require.NotNil(t, first)
	w.tick(t.Context())
	select {
	case <-b.Ready():
		t.Fatal("same seat offered twice")
	default:
	}
	held[1].Handle.Release()
	require.Same(t, first, b.Close().Signal)
	for range 2 {
		sel, err := concSelect(s)
		require.NoError(t, err)
		first.Settled()
		t.Cleanup(sel.Handle.Release)
	}
}

func TestAdmissionConcAccountRemovedRetry(t *testing.T) {
	mr, c := newConcTestRedis(t)
	loader := newMemLoader(map[int64][]*domain.Account{10: {concChatAcc(1, 4)}})
	s := newSched(t, loader)
	s.SetInstancesProvider(fixedN(2))
	w := NewConcSyncWorker(s, c, "a", nil)
	concSetCur(s, 1, 1)
	w.tick(t.Context())
	before := s.concView.Load()
	loader.mu.Lock()
	delete(loader.byGroup, 10)
	loader.mu.Unlock()
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce() // stage → publish
	_, present := s.View().Account(1)
	require.False(t, present)
	failed, cancel := context.WithCancel(t.Context())
	cancel()
	w.tick(failed)
	require.Equal(t, int64(1), w.errs.Load(), "removed account still owes a final zero")
	require.Same(t, before, s.concView.Load())
	w.tick(t.Context())
	require.Zero(t, w.errs.Load())
	require.Equal(t, int64(1), before.accounts[admission.ResourceKey{ID: 1}].selfLast, "published view is immutable")
	raw, err := c.HGet(t.Context(), concAccountPrefix+"1", "a").Result()
	require.NoError(t, err)
	require.Regexp(t, `^0 \d+$`, raw)
	base := mr.CommandCount()
	w.tick(t.Context())
	require.Equal(t, base, mr.CommandCount())
}

// share 公式矩阵：floor / max(1) / N=1 恒等。
func TestConcShareFormulaMatrix(t *testing.T) {
	cases := []struct {
		limit, n, want int
	}{
		{limit: 9, n: 3, want: 3},  // 整除 floor
		{limit: 10, n: 3, want: 3}, // 非整除 floor（Σ份额 ≤ limit）
		{limit: 5, n: 1, want: 5},  // N=1 恒等（结构短路前提）
		{limit: 7, n: 7, want: 1},
		{limit: 2, n: 4, want: 1}, // limit<N 退化形态 max(1)
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, concShare(tc.limit, tc.n),
			"share(%d,%d)", tc.limit, tc.n)
	}
}

// N 从 3→1→3 变化即时生效且在途继承：N 只是现读除数，无模式无转换。
// 超份额无视图时 fail-open 按「全额 limit」本地判定放行至真上限；有新鲜视图
// 时才按对账聚合判定。
func TestConcShareDynamicNInflightInheritance(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 9)})
	n := &varN{}
	n.v.Store(3)
	s.SetInstancesProvider(n)

	for range 3 { // N=3 share=3：占满 fast-path 份额
		_, err := concSelect(s)
		require.NoError(t, err)
	}
	for range 6 { // 超份额、无视图 → fail-open 全额本地（4..9 ≤ 9 放行）
		_, err := concSelect(s)
		require.NoError(t, err, "fail-open 全额本地判定放行")
	}
	_, err := concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "真上限 9 兜底：第 10 笔拒绝")

	// N→1 即时生效：share=limit=9，但真上限兜底不变（在途 9 继承，全拒）
	n.v.Store(1)
	for range 2 {
		_, err := concSelect(s)
		require.ErrorIs(t, err, api.ErrAttemptsExhausted, "在途继承：满载时 N 切换不放行")
	}
	require.Equal(t, int64(9), concCur(s, 1), "在途计数不受 N 切换影响")

	// 释放 6 笔 → 在途 3；N→3：share=3 恰满，超份额借位经新鲜单实例视图
	// （effective≈L_now）放行至真上限
	for range 6 {
		releaseByID(s, 1)
	}
	s.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{
		{ID: 1}: {total: 3, selfLast: 3, at: time.Now()},
	}})
	sel, err := concSelect(s)
	require.NoError(t, err, "超份额借位：effective=3−3+4=4 < 9")
	require.Equal(t, int64(1), sel.AccountID)
	sel.Handle.Release()
}

// A3 扫描语义四态（spec §1.1 判定嵌入扫描循环——借位拒绝=换号，不是拒流）：
// 借位放行 / 视图满换号 / 全员视图满 ErrAttemptsExhausted / 陈旧视图 fail-open。
// 两账号场景断言与加权轮询游标相位无关（任一访问序收敛同一结果）。
func TestClusterViewScanSemantics(t *testing.T) {
	fresh := func(total, selfLast int64) concSnap {
		return concSnap{total: total, selfLast: selfLast, at: time.Now()}
	}
	staled := func(total, selfLast int64) concSnap {
		return concSnap{total: total, selfLast: selfLast,
			at: time.Now().Add(-concViewStale - time.Second)}
	}

	// 态 1 借位放行：单账号在途恰达份额（cur=share=2），新鲜视图对账放行借位。
	s1 := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4)})
	s1.SetInstancesProvider(fixedN(2)) // share 2
	concSetCur(s1, 1, 2)
	s1.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{{ID: 1}: fresh(2, 2)}})
	sel, err := concSelect(s1)
	require.NoError(t, err, "借位放行：effective=2−2+3=3 < 4")
	require.Equal(t, int64(1), sel.AccountID)
	sel.Handle.Release()

	// 态 2 视图满换号：账号 1 超份额且视图满（eff=5≥4）被跳过 → 选到账号 2
	// （fast-path 份额内，与扫描起点无关）。
	s2 := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4), concChatAcc(2, 4)})
	s2.SetInstancesProvider(fixedN(2))
	concSetCur(s2, 1, 2)
	concSetCur(s2, 2, 1)
	s2.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{{ID: 1}: fresh(4, 2)}})
	sel, err = concSelect(s2)
	require.NoError(t, err)
	require.Equal(t, int64(2), sel.AccountID, "视图满候选被跳过换下一候选")
	sel.Handle.Release()

	// 态 3 全员视图满 → ErrAttemptsExhausted：账号 1 本地达真上限、账号 2 超份额且
	// 视图满（eff=4−2+3=5 ≥ 4）——借用拒绝是换号，换无可换即拒绝。
	s3 := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4), concChatAcc(2, 4)})
	s3.SetInstancesProvider(fixedN(2))
	concSetCur(s3, 1, 4)
	concSetCur(s3, 2, 2)
	s3.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{{ID: 2}: fresh(4, 2)}})
	_, err = concSelect(s3)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted)

	// 态 4 陈旧 fail-open：同态 3 的"仅账号 1 有本地余量"布局，新鲜视图下
	// 账号 1 借位被拒 → ErrAttemptsExhausted；视图老化后 fail-open 按「全额 limit」
	// 本地判定放行账号 1（唯一差异 = 视图陈旧性）。
	s4 := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4), concChatAcc(2, 4)})
	s4.SetInstancesProvider(fixedN(2))
	concSetCur(s4, 1, 2)
	concSetCur(s4, 2, 4)
	s4.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{
		{ID: 1}: fresh(4, 2), {ID: 2}: fresh(4, 4),
	}})
	_, err = concSelect(s4)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "新鲜视图：账号 1 借位被拒、账号 2 达真上限")
	s4.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{
		{ID: 1}: staled(4, 2), {ID: 2}: staled(4, 4),
	}})
	sel, err = concSelect(s4)
	require.NoError(t, err, "陈旧视图 fail-open：账号 1 全额本地可选（3 ≤ 4）")
	require.Equal(t, int64(1), sel.AccountID)
	sel.Handle.Release()
}

// A3 补充——concAllows 判定边界：公式两侧、无视图/条目缺失/陈旧 fail-open。
func TestClusterViewJudgmentBoundaries(t *testing.T) {
	// 无视图：fail-open 全额本地（lnow ≤ limit 放行 / > limit 拒绝）
	key := admission.ResourceKey{ID: 1}
	require.True(t, concAllows(nil, key, 6, 6))
	require.False(t, concAllows(nil, key, 6, 7))

	stale := time.Now().Add(-concViewStale - time.Second)
	view := &clusterView{accounts: map[admission.ResourceKey]concSnap{
		{ID: 1}: {total: 7, selfLast: 3, at: time.Now()},
		{ID: 9}: {total: 7, selfLast: 3, at: stale},
	}}
	// 新鲜条目：effective = 7−3+L_now
	require.True(t, concAllows(view, key, 6, 1), "effective=5 < 6 放行")
	require.True(t, concAllows(view, key, 6, 0), "effective=4 < 6 放行")
	require.False(t, concAllows(view, key, 6, 2), "effective=6 ≥ 6 拒绝")
	// 条目缺失（他账号有视图、本账号无）→ fail-open
	require.True(t, concAllows(view, admission.ResourceKey{ID: 99}, 6, 6), "缺失条目全额本地")
	require.False(t, concAllows(view, admission.ResourceKey{ID: 99}, 6, 7))
	// 条目陈旧 → fail-open（不采信旧聚合）
	require.True(t, concAllows(view, admission.ResourceKey{ID: 9}, 6, 6), "陈旧条目全额本地（非对账判定）")
	require.False(t, concAllows(view, admission.ResourceKey{ID: 9}, 6, 7))
}

// A4 对账收敛：占用 ≤1 tick 出现在视图；绝对值覆盖写杀漂移；EXPIRE 续期/TTL 自灭。
func TestAccConcReconciliationConverges(t *testing.T) {
	mr, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 8)})
	s.SetInstancesProvider(fixedN(2))
	w := NewConcSyncWorker(s, c, "inst-a", nil)
	ctx := context.Background()

	_, err := concSelect(s)
	require.NoError(t, err)
	w.tick(ctx) // 同步一 tick：占用即出现在视图（≤1 tick 收敛）
	cv := s.concView.Load()
	require.NotNil(t, cv)
	require.Equal(t, int64(1), cv.accounts[admission.ResourceKey{ID: 1}].selfLast, "在途 1 上报")
	require.GreaterOrEqual(t, cv.accounts[admission.ResourceKey{ID: 1}].total, int64(1))

	// 绝对值覆盖写：再占 3 笔 → 下个 tick selfLast=4（非增量累加 1+3）
	for range 3 {
		_, err := concSelect(s)
		require.NoError(t, err)
	}
	w.tick(ctx)
	cv = s.concView.Load()
	require.Equal(t, int64(4), cv.accounts[admission.ResourceKey{ID: 1}].selfLast, "每 tick 绝对值覆盖写（杀漂移）")

	// EXPIRE 续期：键带 TTL；worker 停摆 + FastForward 过期窗 → 键自灭（防遗弃累积）
	ttl, err := c.TTL(ctx, concAccountPrefix+"1").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, 15*time.Second, "EXPIRE 16s 已续期")
	raw, err := c.HGet(ctx, concAccountPrefix+"1", "inst-a").Result()
	require.NoError(t, err)
	require.Regexp(t, `^4 \d{13}$`, raw, "value 形如 \"<L> <unixmilli>\"")
	mr.FastForward(concKeyTTL + time.Second)
	cnt, err := c.Exists(ctx, concAccountPrefix+"1").Result()
	require.NoError(t, err)
	require.Zero(t, cnt, "全体消亡后键 EXPIRE 自灭")
}

// A4 补充——对账聚合：陈旧字段剔除（ts 早于 now−4s 不计入）+ selfLast 取本次上报值。
// 幽灵字段用回填 ts 直写 HASH，全部确定性。
func TestAccConcAggregationFreshnessAndSelfLast(t *testing.T) {
	_, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(7, 10)})
	w := NewConcSyncWorker(s, c, "inst-self", nil)

	// 他实例新鲜字段 + 幽灵陈旧字段（ts 回填 5s 前）直写 HASH
	nowMS := time.Now().UnixMilli()
	require.NoError(t, c.HSet(context.Background(), concAccountPrefix+"7",
		"inst-other", strconv.FormatInt(3, 10)+" "+strconv.FormatInt(nowMS, 10)).Err())
	require.NoError(t, c.HSet(context.Background(), concAccountPrefix+"7",
		"ghost", strconv.FormatInt(9, 10)+" "+strconv.FormatInt(nowMS-int64((concFieldStale+time.Second)/time.Millisecond), 10)).Err())

	concSetCur(s, 7, 2) // 在途 > 0 才上报 → 本实例字段入聚合
	w.tick(context.Background())

	cv := s.concView.Load()
	require.NotNil(t, cv, "tick 后视图换入")
	snap, ok := cv.accounts[admission.ResourceKey{ID: 7}]
	require.True(t, ok)
	require.Equal(t, int64(3+2), snap.total, "新鲜字段求和（自身 2 + 他实例 3），幽灵 9 陈旧剔除")
	require.Equal(t, int64(2), snap.selfLast, "selfLast = 本次上报值（精化基准）")

	// 判定精化端到端：N=2 share=5，L_now=3 → effective=3−2+3=4 < 10 放行；
	// 推到真上限边缘 → effective=5−2+10=13 ≥ 10 拒绝
	s.SetInstancesProvider(fixedN(2))
	sel, err := concSelect(s)
	require.NoError(t, err)
	require.Equal(t, int64(7), sel.AccountID)
	concSetCur(s, 7, 9) // 推到真上限边缘（绕开 Select 直写）
	_, err = concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "effective=5−2+10=13 ≥ 10 拒绝")
	require.Equal(t, int64(9), concCur(s, 7), "拒绝笔不占槽")
}

// A5 fail-open 结构性质（spec §3/验收 §3）：miniredis 关闭 → tick 失败（errs
// 为确定性信号）、视图冻结不换入 → 陈旧后自动退化全额放行（真上限内无
// ErrAttemptsExhausted 风暴）；同端口恢复 → ≤ 数 tick 换入新视图回归共识。
func TestAccConcFailOpenOnRedisOutageAndRecover(t *testing.T) {
	mr := miniredis.NewMiniRedis()
	require.NoError(t, mr.StartAddr("127.0.0.1:0"))
	t.Cleanup(func() { mr.Close() })
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })

	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 6)}) // N=2 → share 3
	s.SetInstancesProvider(fixedN(2))
	w := NewConcSyncWorker(s, c, "inst-a", nil)
	require.NoError(t, w.Start(t.Context()))
	t.Cleanup(func() { _ = w.Close(context.Background()) })

	for range 3 { // 份额内占用进入视图
		_, err := concSelect(s)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { // ≤1 tick：视图建立
		cv := s.concView.Load()
		return cv != nil && time.Since(cv.accounts[admission.ResourceKey{ID: 1}].at) < concViewStale
	}, 3*time.Second, 10*time.Millisecond, "视图建立")

	sel, err := concSelect(s)
	require.NoError(t, err, "超份额借位：effective=3−3+4=4 < 6")

	addr := mr.Addr() // Close 后不可读，先取
	mr.Close()
	// 冻结证明：连续两个失败 tick 之间视图指针不变（确定性信号，无 sleep）
	errs1 := w.errs.Load()
	require.Eventually(t, func() bool { return w.errs.Load() >= errs1+1 },
		8*time.Second, 20*time.Millisecond, "tick 失败可观测（冻结语义进入）")
	vFrozen := s.concView.Load()
	errs2 := w.errs.Load()
	require.Eventually(t, func() bool { return w.errs.Load() >= errs2+1 },
		8*time.Second, 20*time.Millisecond, "第二个失败 tick")
	require.Same(t, vFrozen, s.concView.Load(), "故障期视图冻结（不换入新快照）")

	// 手工老化冻结视图（模拟 4s 真实时钟流逝——不 sleep）
	aged := &clusterView{accounts: make(map[admission.ResourceKey]concSnap, len(vFrozen.accounts))}
	for id, sn := range vFrozen.accounts {
		sn.at = time.Now().Add(-concViewStale - time.Second)
		aged.accounts[id] = sn
	}
	s.concView.Store(aged)

	// 陈旧 → fail-open 全额本地：真上限 6 内继续放行（无 ErrAttemptsExhausted 风暴），
	// 第 7 笔拒绝（本地真上限兜底不受故障影响）
	for range 2 {
		_, err := concSelect(s)
		require.NoError(t, err, "fail-open 全额放行（≤6）")
	}
	_, err = concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "真上限兜底：7 > 6 拒绝")
	sel.Handle.Release()
	releaseByID(s, 1)
	releaseByID(s, 1)
	require.Equal(t, int64(3), concCur(s, 1), "回到持 3 笔基态")

	// 同端口重启 → 连接池自动重连，≤数 tick 换入新视图回归共识
	restarted := miniredis.NewMiniRedis()
	require.NoError(t, restarted.StartAddr(addr))
	t.Cleanup(func() { restarted.Close() })
	require.Eventually(t, func() bool {
		cv := s.concView.Load()
		return cv != nil && cv != aged && time.Since(cv.accounts[admission.ResourceKey{ID: 1}].at) < concViewStale
	}, 8*time.Second, 10*time.Millisecond, "恢复后新视图换入")
	require.Eventually(t, func() bool { // 绝对值覆盖写收敛到当前在途 3
		return s.concView.Load().accounts[admission.ResourceKey{ID: 1}].selfLast == 3
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(0), w.errs.Load(), "成功 tick 清错误态")

	// 共识回归实证：他实例报 3 → 聚合 6 → 第 4 笔借位被拒（不再 fail-open 放行）
	require.NoError(t, c.HSet(context.Background(), concAccountPrefix+"1",
		"inst-b", "3 "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
	require.Eventually(t, func() bool { return s.concView.Load().accounts[admission.ResourceKey{ID: 1}].total == 6 },
		3*time.Second, 10*time.Millisecond, "他实例字段进聚合")
	_, err = concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "effective=6−3+4=7 ≥ 6 借位被拒（共识恢复）")
	releaseByID(s, 1)
	releaseByID(s, 1)
	releaseByID(s, 1)
}

// A6 Release 形状 + CAS 封顶竞态：Select/Release 路径零 Redis 命令；并发双借
// 不过真上限（CAS 天然封顶，无需新锁）——8 goroutine 并发风暴下在途峰值恒 ≤ 4。
func TestAccConcReleaseShapeAndBorrowCapRace(t *testing.T) {
	mr, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4)})
	s.SetInstancesProvider(fixedN(2))
	NewConcSyncWorker(s, c, "inst-a", nil) // 客户端在场但未启动：请求路径零命令

	base := mr.CommandCount()
	sel, err := concSelect(s)
	require.NoError(t, err)
	require.Equal(t, int64(1), sel.AccountID)
	sel.Handle.Release()
	require.Zero(t, concCur(s, 1), "Release 净零")
	require.Zero(t, mr.CommandCount()-base, "Select/Release 路径零 Redis 命令")

	var held [4]*Selection
	for i := range held {
		held[i], err = concSelect(s)
		require.NoError(t, err)
	}
	require.Equal(t, int64(4), concCur(s, 1))
	_, err = concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "已持有 4 笔租约，第 5 笔必须拒绝")
	held[0].Handle.Release()
	held[0], err = concSelect(s)
	require.NoError(t, err, "释放一笔后可立即补位")
	require.Equal(t, int64(4), concCur(s, 1))
	for _, lease := range held {
		lease.Handle.Release()
	}
	require.Zero(t, concCur(s, 1), "补位后全部释放")

	// 并发双借封顶竞态（A8 -race 家族载体）：无视图 fail-open 下并发争抢，
	// 在途峰值恒 ≤ 真上限 4——借用放行落入既有 CAS(cur, cur+1)，双借同时过
	// limit−1 时第二个 CAS 必败（换下一候选/重扫，不拒流不超限）。
	var inflight, peak atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				sel, err := concSelect(s)
				if err != nil {
					continue // 满载拒绝：合法形态（保守多拒）
				}
				cur := max(inflight.Add(1), concCur(s, 1))
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				// 先减影子计数，避免槽位一归还就被补位时重复计数。
				inflight.Add(-1)
				sel.Handle.Release()
			}
		})
	}
	wg.Wait()
	require.LessOrEqual(t, peak.Load(), int64(4), "CAS 封顶：并发双借不过真上限")
	require.Zero(t, inflight.Load(), "风暴后全部释放")
	require.Zero(t, concCur(s, 1), "计数器净零（Select 成功数 == Release 数）")
	require.Zero(t, mr.CommandCount()-base, "并发借用与释放全程零 Redis 命令")
}

// A7 继承回归：reload/rebuild 计数继承不影响上报与判定——继承后
// 上报读当前 byID 快照天然安全，借位判定按继承值正确工作。
func TestAccConcInheritedCounterReporting(t *testing.T) {
	_, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 6)})
	s.SetInstancesProvider(fixedN(2)) // share 3
	w := NewConcSyncWorker(s, c, "inst-a", nil)
	ctx := context.Background()

	concSetCur(s, 1, 3) // 模拟在途 3（恰达份额）
	w.tick(ctx)
	cv := s.concView.Load()
	require.NotNil(t, cv)
	require.Equal(t, int64(3), cv.accounts[admission.ResourceKey{ID: 1}].selfLast, "上报值 = 当前在途")

	// reload 重建 继承——实例指针不变计数连续，Runtime 可见
	require.NoError(t, s.InvalidateAllSync())
	rt, ok := s.Runtime(1)
	require.True(t, ok)
	require.Equal(t, int64(3), rt.Concurrency, "reload 后计数继承（不回退）")

	// 继承后上报判定正确：tick 读重建后的 byID，仍报 3；借位判定按其工作
	w.tick(ctx)
	cv = s.concView.Load()
	require.Equal(t, int64(3), cv.accounts[admission.ResourceKey{ID: 1}].selfLast, "重建后上报继承值")
	sel, err := concSelect(s)
	require.NoError(t, err, "借位放行：effective=3−3+4=4 < 6（判定基于继承计数）")
	require.Equal(t, int64(1), sel.AccountID)

	// 视图聚合推满 → 借位被拒（继承计数 + 新鲜对账联合判定）
	concSetCur(s, 1, 4)
	s.concView.Store(&clusterView{accounts: map[admission.ResourceKey]concSnap{
		{ID: 1}: {total: 6, selfLast: 4, at: time.Now()},
	}})
	_, err = concSelect(s)
	require.ErrorIs(t, err, api.ErrAttemptsExhausted, "effective=6−4+5=7 ≥ 6 拒绝")

	for range 4 {
		releaseByID(s, 1)
	}
	require.Zero(t, concCur(s, 1), "净零收尾")
}

// worker 生命周期契约：nil client Start 安全 no-op（无视图=全额本地）；未 Start
// Close 安全；Start/Close 幂等；循环在跑（≤数 tick 出视图）。
func TestAccConcWorkerLifecycle(t *testing.T) {
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 2)})
	wNil := NewConcSyncWorker(s, nil, "inst-nil", nil)
	require.NoError(t, wNil.Start(t.Context()), "nil client Start no-op")
	require.NoError(t, wNil.Close(context.Background()))
	require.Nil(t, s.concView.Load(), "nil client 恒无视图")

	_, c := newConcTestRedis(t)
	w := NewConcSyncWorker(s, c, "inst-a", nil)
	require.NoError(t, w.Close(context.Background()), "未 Start Close 安全")
	require.NoError(t, w.Start(t.Context()))
	require.NoError(t, w.Start(t.Context()), "Start 幂等")
	require.Equal(t, "account-conc-sync", w.Name())
	concSetCur(s, 1, 1)
	require.Eventually(t, func() bool {
		cv := s.concView.Load()
		return cv != nil && cv.accounts[admission.ResourceKey{ID: 1}].selfLast == 1
	}, 3*time.Second, 10*time.Millisecond, "循环在跑（≤数 tick 出视图）")
	require.NoError(t, w.Close(context.Background()))
	require.NoError(t, w.Close(context.Background()), "Close 幂等")
}

// Stats 观测（spec conc-sync-ops-stats）：与 proxy 孪生同键集；正常 tick →
// ok=true+账号条目数；Redis 断连 → 冻结视图 + 错误态可见。
func TestAccConcWorkerStats(t *testing.T) {
	mr, c := newConcTestRedis(t)
	s := newTestScheduler(t, []*domain.Account{concChatAcc(1, 4)})
	s.SetInstancesProvider(fixedN(2))
	w := NewConcSyncWorker(s, c, "inst-a", nil)

	st := w.Stats().(concSyncStats)
	require.True(t, st.LastTickOk)
	require.Zero(t, st.ConsecutiveErrors)
	require.Zero(t, st.TrackedEntries)

	_, err := concSelect(s)
	require.NoError(t, err)
	w.tick(context.Background())
	st = w.Stats().(concSyncStats)
	require.True(t, st.LastTickOk)
	require.Zero(t, st.ConsecutiveErrors)
	require.Equal(t, int64(1), st.TrackedEntries)

	mr.Close()
	w.tick(context.Background())
	st = w.Stats().(concSyncStats)
	require.False(t, st.LastTickOk)
	require.Equal(t, int64(1), st.ConsecutiveErrors)
	require.Equal(t, int64(1), st.TrackedEntries) // 冻结视图仍在场
}
