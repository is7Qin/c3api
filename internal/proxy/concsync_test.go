// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/redisx"
)

// --- 并发门份额+借用测试（spec conc-share-borrow-gate §2 表格；-race 门禁） ---
//
// 测试基座：miniredis + redisx.Open（dogfood 全仓唯一构造点纪律）；等待一律
// require.Eventually 轮询谓词或同步 tick 直调（同包私有方法），零 sleep。
// 视图陈旧边界不靠真实时钟推进——手工构建/老化 clusterView（at 直接置过去），
// 字段陈旧用回填 ts 直写 HASH，全部确定性。

// dynN 可变 N 的 InstancesProvider 测试桩（fakeInstances 是固定值，N 切换场景需可变）。
type dynN struct{ v atomic.Int32 }

func (d *dynN) ClusterInstances() int { return int(d.v.Load()) }

// newTestGateRedis miniredis 基座（discovery_test.go 同款）。
func newTestGateRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })
	return mr, c
}

// newConcAuth 构造已 Reload 的 Auth（keys 快照就位 → gate 计数器与受限元数据可查）。
func newConcAuth(t *testing.T, keys map[string]domain.KeyMeta) *Auth {
	t.Helper()
	a := NewAuth(noopKeyLoader{keys: keys}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, a.Reload(context.Background()))
	return a
}

// 结构短路：N=1 时 share=limit → 超份额分支数学上不可达，acquire/release/
// quotaExhausted/deductQuota 全路径零 Redis 命令（含视图在场时——判定是纯内存
// 原子读）。worker 未启动（请求路径本就不含 worker；构造亦零副作用）。
func TestConcN1StructuralShortCircuit(t *testing.T) {
	mr, c := newTestGateRedis(t)
	meta := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 4, HasQuota: true, Quota: 100}
	a := newConcAuth(t, map[string]domain.KeyMeta{"h": meta})
	g := a.gate
	g.SetInstancesProvider(fakeInstances(1))
	NewConcSyncWorker(a, c, "inst-a", nil) // 构造零副作用（未启动）

	base := mr.CommandCount()
	lvl, ok := g.acquire(meta)
	require.True(t, ok)
	require.Equal(t, 1, lvl)
	for range 3 { // 占到 user 限额 4（份额=limit，全部 fast-path）
		lvl, ok = g.acquire(meta)
		require.True(t, ok)
		require.Equal(t, 1, lvl)
	}
	lvlOver, okOver := g.acquire(meta)
	require.False(t, okOver, "N=1 第 5 笔超限拒绝（与 main 分支同点）")
	require.Zero(t, lvlOver)
	require.Equal(t, int64(4), g.store.Load().users[1].Load(), "拒绝笔计数已回滚")

	// 视图在场（新鲜）：判定走内存原子读，依旧零 Redis、同点拒绝
	g.cluster.Store(&clusterView{
		users: map[int64]concSnap{1: {total: 4, selfLast: 4, at: time.Now()}},
		keys:  map[int64]concSnap{},
	})
	_, okBorrow := g.acquire(meta)
	require.False(t, okBorrow, "N=1 视图路径同样同点拒绝")

	g.release(meta, lvl)
	g.quotaExhausted(meta)
	g.deductQuota(1, 7)
	require.Zero(t, mr.CommandCount()-base, "全路径零 Redis 命令（公理 2 钉死）")
}

func TestAdmissionConcGateRemoteHeadroom(t *testing.T) {
	for _, layer := range []string{"user", "key"} {
		t.Run(layer, func(t *testing.T) {
			mr, c := newTestGateRedis(t)
			m := domain.KeyMeta{UserID: 7, KeyID: 7, UserMaxConc: 8}
			if layer == "key" {
				m.KeyMaxConc, m.UserMaxConc = 8, 0
			}
			a := newConcAuth(t, map[string]domain.KeyMeta{"key": m})
			b := newConcAuth(t, map[string]domain.KeyMeta{"key": m})
			wa, wb := NewConcSyncWorker(a, c, "a", nil), NewConcSyncWorker(b, c, "b", nil)
			a.SetInstancesProvider(fakeInstances(2))
			b.SetInstancesProvider(fakeInstances(2))
			var level int
			for range 4 {
				var ok bool
				level, ok = a.Acquire(m)
				require.True(t, ok)
				_, ok = b.Acquire(m)
				require.True(t, ok)
			}
			tick := func() { wa.tick(t.Context()); wb.tick(t.Context()) }
			tick()
			_, ok := b.Acquire(m)
			require.False(t, ok)
			snap := b.gate.store.Load()
			target, other := snap.users[7], snap.keys[7]
			if layer == "key" {
				target, other = other, target
			}
			q := admission.New(4)
			watch := func(counter *gateCounter) *admission.Ticket {
				ticket := q.Begin(7, 7, m.UserMaxConc, m.KeyMaxConc, 0)
				require.NotNil(t, ticket)
				ticket.Watch(admission.Target{Signal: &counter.availability})
				t.Cleanup(func() { ticket.Close() })
				return ticket
			}
			one, two, three := watch(target), watch(target), watch(target)
			// 3 + 第 5 笔 == 8：虽然远端在途下降，但严格借位仍无余量。
			a.Release(m, level)
			tick()
			select {
			case <-one.Ready():
				t.Fatal("a decline without borrowable headroom must not wake")
			default:
			}
			unrelated := watch(other)
			for range 2 {
				a.Release(m, level)
			}
			tick() // remote 1: only the 5th and 6th are eligible
			require.Same(t, &target.availability, one.Close().Signal)
			require.Same(t, &target.availability, two.Close().Signal)
			wb.tick(t.Context())
			require.Nil(t, unrelated.Close().Signal, "same numeric ID in another layer")
			select {
			case <-three.Ready():
				t.Fatal("excess wake or replayed unchanged headroom")
			default:
			}
			for range 2 {
				_, ok = b.Acquire(m)
				require.True(t, ok)
				target.availability.Settled() // matching retry, not ticket.Close, retires the offer
			}
			_, ok = b.Acquire(m)
			require.False(t, ok, "1 + 7 == 8")
			// B is already borrowing two. A's 3 → 0 can only free a single new slot.
			for range 2 {
				_, ok = a.Acquire(m)
				require.True(t, ok)
			}
			tick()
			extra := watch(target)
			if layer == "key" {
				a.SetInstancesProvider(fakeInstances(1)) // sender sees scale-down first; still owes the zero
			}
			for range 3 {
				a.Release(m, level)
			}
			tick()
			require.Same(t, &target.availability, three.Close().Signal, "final zero frees one borrow")
			require.Nil(t, extra.Close().Signal, "already occupied borrowed slots cannot wake twice")
			base := mr.CommandCount()
			wa.tick(t.Context())
			_, ok = b.Acquire(m)
			require.True(t, ok)
			target.availability.Settled()
			_, ok = b.Acquire(m)
			require.False(t, ok, "fresh remote zero still uses strict <")
			require.Equal(t, base, mr.CommandCount(), "idle sender and gate checks do not touch Redis")
		})
	}
}

func TestAdmissionConcGateReceiver(t *testing.T) {
	for _, layer := range []string{"user", "key"} {
		for _, tc := range []struct {
			name                           string
			oldN, n                        fakeInstances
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
			t.Run(layer+"/"+tc.name, func(t *testing.T) {
				_, c := newTestGateRedis(t)
				m := domain.KeyMeta{UserID: 1, KeyID: 2}
				limit, key := &m.UserMaxConc, concUserPrefix+"1"
				if layer == "key" {
					limit, key = &m.KeyMaxConc, concKeyPrefix+"2"
				}
				*limit = tc.oldLimit
				a := newConcAuth(t, map[string]domain.KeyMeta{"key": m})
				a.SetInstancesProvider(tc.oldN)
				w := NewConcSyncWorker(a, c, "a", nil)
				remote := func(n string) {
					require.NoError(t, c.HSet(t.Context(), key, "b", n+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
				}
				for range tc.local {
					_, ok := a.Acquire(m)
					require.True(t, ok)
				}
				remote(tc.before)
				w.tick(t.Context())
				prev := a.gate.cluster.Load()
				apply := func() {
					a.SetInstancesProvider(tc.n)
					if tc.limit != tc.oldLimit {
						*limit = tc.limit
						a.Upsert("key", m)
					}
				}
				// A restrictive live policy can block before the report refreshes.
				early := tc.oldN < tc.n || tc.oldLimit > tc.limit
				if early {
					apply()
				}
				keyFacts := projectKey(m)
				_, blocked := a.gate.take(a.gate.store.Load(), &keyFacts, true)
				require.NotNil(t, blocked.counter)
				require.Equal(t, layer == "key", blocked.key)
				q := admission.New(tc.opened + 1)
				var tickets []*admission.Ticket
				for range tc.opened + 1 {
					ticket := q.Begin(1, 2, 0, 0, 0)
					ticket.Watch(admission.Target{Signal: &blocked.counter.availability})
					tickets = append(tickets, ticket)
				}
				if !early {
					apply()
				}
				remote(tc.after)
				failed, cancel := context.WithCancel(t.Context())
				cancel()
				w.tick(failed)
				require.Same(t, prev, a.gate.cluster.Load())
				select {
				case <-tickets[0].Ready():
					t.Fatal("failed publication signaled")
				default:
				}
				w.tick(t.Context())
				for _, ticket := range tickets[:tc.opened] {
					require.Same(t, &blocked.counter.availability, ticket.Close().Signal)
				}
				w.tick(t.Context()) // same headroom, local leases still held
				require.Nil(t, tickets[tc.opened].Close().Signal, "excess or repeated hint")
				for range tc.opened {
					_, ok := a.Acquire(m)
					require.True(t, ok)
					blocked.counter.availability.Settled()
				}
				_, ok := a.Acquire(m)
				require.False(t, ok)
			})
		}
	}
}

func TestAdmissionConcGateClampedReceiver(t *testing.T) {
	_, c := newTestGateRedis(t)
	p := admissionGateProxy(t, 20, 0)
	defer p.StopAdmission()
	p.cfg.LowBalanceConcCap, p.cfg.LowBalanceConcThresholdMilli = 5, 10
	p.bill = &BillingHooks{Balances: reloadBalances(t, map[int64]int64{1: 1})}
	p.SetInstancesProvider(fakeInstances(3))
	_, _, holder := holdAdmissionGate(t, p, "ck-1")
	require.Equal(t, 5, holder.meta.UserMaxConc)
	w := NewConcSyncWorker(p.auth, c, "a", nil)
	require.NoError(t, c.HSet(t.Context(), concUserPrefix+"1", "b", "4 "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
	w.tick(t.Context())

	// The nominal ceiling remains 15. Only this waiter's frozen cap opens
	// a slot (share 1 → 2), without any release or decline in remote usage.
	promoted := parkInvalidChat(t, p, false)
	p.SetInstancesProvider(fakeInstances(2))
	w.tick(t.Context())
	promoted()
	require.EqualValues(t, 1, p.auth.InFlightUsers()[1])
}

// The wait counter is incremented only after subscription and a failed recheck.
func parkInvalidChat(t *testing.T, p *Proxy, key bool) func() {
	t.Helper()
	episodes := &p.admission.user
	if key {
		episodes = &p.admission.key
	}
	r, out := chatReq("ck-1"), httptest.NewRecorder()
	r.Body = io.NopCloser(bytes.NewBufferString("!"))
	done := make(chan struct{})
	go func() { p.HandleChat(out, r); close(done) }()
	require.Eventually(t, func() bool { return episodes.Load() == 1 }, time.Second, time.Millisecond)
	return func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("waiting handler never finished")
		}
		require.Equal(t, 400, out.Code, "resumed handler must reach body validation")
		require.Zero(t, p.admission.timeout.Load())
		require.EqualValues(t, 1, p.admission.admitted.Load())
	}
}

type onConcPipeline func()

func (f onConcPipeline) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (f onConcPipeline) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (f onConcPipeline) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		f()
		return next(ctx, cmds)
	}
}

func TestAdmissionConcGateWake(t *testing.T) {
	for _, layer := range []string{"user", "key"} {
		for _, tc := range []struct {
			name             string
			initial, blocked int
			remote           string
		}{
			{"lower_then_shrink", 16, 8, "4"},
			{"same_endpoints", 8, 4, "0"},
			{"first_publication", 4, 4, "0"},
			{"omitted_after_zero", 4, 8, "4"},
		} {
			t.Run(layer+"/"+tc.name, func(t *testing.T) {
				mr, c := newTestGateRedis(t)
				p := admissionGateProxy(t, 0, 0)
				defer p.StopAdmission()
				key := layer == "key"
				m := activeKey(1, 1, 10)
				limit, rkey := &m.UserMaxConc, concUserPrefix+"1"
				if key {
					limit, rkey = &m.KeyMaxConc, concKeyPrefix+"1"
				}
				setLimit := func(n int) { *limit = n; p.auth.Upsert("ck-1", m) }
				remote := func(n string) {
					require.NoError(t, c.HSet(t.Context(), rkey, "b", n+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
				}
				setLimit(tc.initial)
				p.SetInstancesProvider(fakeInstances(2))
				w := NewConcSyncWorker(p.auth, c, "a", nil)
				holdFour := func() {
					for range 4 {
						holdAdmissionGate(t, p, "ck-1")
					}
				}
				remote(tc.remote)
				var promoted func()
				if tc.name == "omitted_after_zero" {
					p.auth.Upsert("other", activeKeyWithMax(2, 2, 1))
					holdAdmissionGate(t, p, "other")
					_, _, x := holdAdmissionGate(t, p, "ck-1")
					w.tick(t.Context())
					x.releaseGate()
					w.tick(t.Context())
					last := p.auth.gate.cluster.Load().layer(key)[1]
					require.Zero(t, last.selfLast)
					require.EqualValues(t, 4, last.total)
					setLimit(tc.blocked)
					c.AddHook(onConcPipeline(func() {
						holdFour()
						promoted = parkInvalidChat(t, p, key)
					}))
					base := mr.CommandCount()
					w.tick(t.Context())
					require.Equal(t, 3, mr.CommandCount()-base, "only Y reported; no replay of X's zero")
					require.NotContains(t, p.auth.gate.cluster.Load().layer(key), int64(1))
				} else {
					holdFour()
					if tc.name != "first_publication" {
						w.tick(t.Context())
					}
					setLimit(tc.blocked)
					promoted = parkInvalidChat(t, p, key)
					if tc.name == "lower_then_shrink" {
						p.SetInstancesProvider(fakeInstances(1))
						remote("0")
					}
					prev := p.auth.gate.cluster.Load()
					failed, cancel := context.WithCancel(t.Context())
					cancel()
					w.tick(failed)
					require.Same(t, prev, p.auth.gate.cluster.Load())
					require.EqualValues(t, 1, w.errs.Load())
					switch tc.name {
					case "same_endpoints":
						setLimit(8) // back to C8 before collection
					case "first_publication":
						c.AddHook(onConcPipeline(func() { setLimit(8) })) // after collection, before Store
					}
					w.tick(t.Context())
				}
				require.Zero(t, w.errs.Load())
				require.NotNil(t, promoted)
				promoted()
				require.EqualValues(t, 4, p.auth.InFlightUsers()[1])
				holdAdmissionGate(t, p, "ck-1")
			})
		}
	}
}

func TestAdmissionConcGateReactivatedDuringZero(t *testing.T) {
	testGateReactivated(t, false)
}

func TestAdmissionConcGateReactivatedAfterZero(t *testing.T) {
	testGateReactivated(t, true)
}

func testGateReactivated(t *testing.T, afterZero bool) {
	for _, layer := range []string{"user", "key"} {
		t.Run(layer, func(t *testing.T) {
			mr, c := newTestGateRedis(t)
			m := domain.KeyMeta{UserID: 1, KeyID: 2, UserMaxConc: 4}
			if layer == "key" {
				m.UserMaxConc, m.KeyMaxConc = 0, 4
			}
			y := domain.KeyMeta{UserID: 3, KeyID: 4, UserMaxConc: 1}
			a := newConcAuth(t, map[string]domain.KeyMeta{"key": m, "other": y})
			a.SetInstancesProvider(fakeInstances(2))
			w := NewConcSyncWorker(a, c, "a", nil)
			snap := a.gate.store.Load()
			counter, key, id := snap.users[1], concUserPrefix+"1", m.UserID
			if layer == "key" {
				counter, key, id = snap.keys[2], concKeyPrefix+"2", m.KeyID
			}
			if afterZero {
				_, ok := a.Acquire(y) // 让归零后的下一轮只采样 Y。
				require.True(t, ok)
			}
			remote := func(n string) {
				require.NoError(t, c.HSet(t.Context(), key, "b", n+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
			}
			level, ok := a.Acquire(m)
			require.True(t, ok)
			remote("1")
			w.tick(t.Context())
			a.Release(m, level)
			if afterZero {
				w.tick(t.Context())
				last := a.gate.cluster.Load().layer(layer == "key")[id]
				require.Zero(t, last.selfLast)
				require.Equal(t, int64(1), last.total)
			} else {
				remote("0")
			}
			// 在归零上报或紧接着的 Y-only 上报中重新占满份额，并订阅第 3 笔。
			var ticket *admission.Ticket
			c.AddHook(onConcPipeline(func() {
				if ticket != nil {
					return
				}
				for range 2 {
					_, ok := a.Acquire(m)
					require.True(t, ok)
				}
				_, ok := a.Acquire(m)
				require.False(t, ok)
				ticket = admission.New(1).Begin(1, 2, m.UserMaxConc, m.KeyMaxConc, 0)
				ticket.Watch(admission.Target{Signal: &counter.availability})
				_, ok = a.Acquire(m)
				require.False(t, ok, "recheck still on the old remote report")
			}))
			base := mr.CommandCount()
			w.tick(t.Context())
			require.NotNil(t, ticket)
			if afterZero {
				require.Equal(t, 3, mr.CommandCount()-base, "only Y reported; no replay of X's zero")
				require.NotContains(t, a.gate.cluster.Load().layer(layer == "key"), id)
				remote("0")
				w.tick(t.Context())
			}
			require.Same(t, &counter.availability, ticket.Close().Signal, "reactivated gate has borrowable capacity")
			_, ok = a.Acquire(m)
			require.True(t, ok)
			counter.availability.Settled()
		})
	}
}

func TestAdmissionConcMixedUserLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		highFirst bool
		remote    string
		want      int
	}{
		{"A8_B4", true, "0", 3}, {"A4_B8", false, "0", 3},
		{"A8_B4_one_seat", true, "2", 1}, {"A4_B8_one_seat", false, "2", 1},
		{"deleted", false, "2", 1}, {"clamped_unlimited", false, "2", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newTestGateRedis(t)
			m := activeKeyWithMax(1, 1, 8)
			n := activeKeyWithMax(2, 1, 8)
			m.KeyMaxConc = 8 // keep even a deleted key's occupied counter alive
			a := newConcAuth(t, map[string]domain.KeyMeta{"A": m, "B": n})
			a.SetInstancesProvider(fakeInstances(2))
			w := NewConcSyncWorker(a, c, "a", nil)
			publish := func(remote string) {
				require.NoError(t, c.HSet(t.Context(), concUserPrefix+"1", "b", remote+" "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
				w.tick(t.Context())
			}
			for range 4 {
				level, ok := a.Acquire(m)
				require.True(t, ok)
				t.Cleanup(func() { a.Release(m, level) })
			}
			publish("4")
			lowMeta, highMeta, lowKey := m, n, "A"
			if tc.highFirst {
				lowMeta, highMeta, lowKey = n, m, "B"
			}
			lowMeta.UserMaxConc = 4
			a.Upsert(lowKey, lowMeta)
			q := admission.New(4)
			signal := &a.gate.store.Load().users[1].availability
			watch := func(meta domain.KeyMeta) *admission.Ticket {
				_, ok := a.Acquire(meta)
				require.False(t, ok)
				ticket := q.Begin(1, meta.KeyID, meta.UserMaxConc, meta.KeyMaxConc, 0)
				require.NotNil(t, ticket)
				t.Cleanup(func() { ticket.Close() })
				target := admission.Target{Signal: signal}
				if tc.name == "clamped_unlimited" && meta.KeyID == lowMeta.KeyID {
					target.Clamp = 4
				}
				ticket.Watch(target)
				return ticket
			}
			var low, high *admission.Ticket
			if tc.highFirst {
				high, low = watch(highMeta), watch(lowMeta)
			} else {
				low, high = watch(lowMeta), watch(highMeta)
			}
			rest := []*admission.Ticket{watch(highMeta), watch(highMeta)}
			switch tc.name {
			case "deleted":
				a.Delete(lowKey)
			case "clamped_unlimited":
				lowMeta.UserMaxConc = 0
				a.Upsert(lowKey, lowMeta)
			}
			publish(tc.remote)
			w.tick(t.Context()) // unchanged while the offered owners are delayed
			require.Nil(t, low.Close().Signal)
			require.Same(t, signal, high.Close().Signal)
			for i, ticket := range rest {
				require.Equal(t, i+1 < tc.want, ticket.Close().Signal == signal)
			}
			for range tc.want {
				level, ok := a.Acquire(highMeta)
				require.True(t, ok)
				signal.Settled()
				t.Cleanup(func() { a.Release(highMeta, level) })
			}
			_, ok := a.Acquire(highMeta)
			require.False(t, ok)
		})
	}
}

func TestAdmissionConcGateStaleReport(t *testing.T) {
	p := admissionGateProxy(t, 4, 0)
	p.SetInstancesProvider(fakeInstances(2))
	for range 3 {
		holdAdmissionGate(t, p, "ck-1")
	}
	_, c := newTestGateRedis(t)
	w := NewConcSyncWorker(p.auth, c, "a", nil)
	w.tick(t.Context())
	fresh := p.auth.gate.cluster.Load()
	keyFacts := projectKey(admissionGateKey(t, p))
	_, blocked := p.auth.gate.take(p.auth.gate.store.Load(), &keyFacts, true)
	require.NotNil(t, blocked.counter, "fresh remote zero still denies seat 4")
	signal := &blocked.counter.availability
	ticket := p.waiting.Begin(1, 1, 4, 0, 0)
	ticket.Watch(admission.Target{Signal: signal})
	row := fresh.users[1]
	row.at = time.Now().Add(-concViewStale)
	stale := &clusterView{users: map[int64]concSnap{1: row}}
	p.auth.gate.cluster.Store(stale)
	select {
	case <-ticket.Ready():
		t.Fatal("age alone cannot signal")
	default:
	}
	w.reconcile(fresh, stale)
	require.Same(t, signal, ticket.Close().Signal)
	holdAdmissionGate(t, p, "ck-1")
	signal.Settled()
}

func TestAdmissionConcGateReleaseBudget(t *testing.T) {
	for _, layer := range []string{"user", "key"} {
		t.Run(layer, func(t *testing.T) {
			_, c := newTestGateRedis(t)
			user, key := 4, 0
			if layer == "key" {
				user, key = 0, 4
			}
			p := admissionGateProxy(t, user, key)
			_, _, a := holdAdmissionGate(t, p, "ck-1")
			_, _, b := holdAdmissionGate(t, p, "ck-1")
			holdAdmissionGate(t, p, "ck-1")
			holdAdmissionGate(t, p, "ck-1")
			w := NewConcSyncWorker(p.auth, c, "a", nil)
			w.tick(t.Context())
			watch := func() *admission.Ticket {
				_, blocked := p.auth.gate.take(p.auth.gate.store.Load(), &a.meta, true)
				require.NotNil(t, blocked.counter)
				ticket := p.waiting.Begin(1, 1, a.meta.UserMaxConc, a.meta.KeyMaxConc, 0)
				ticket.Watch(admission.Target{Signal: &blocked.counter.availability})
				return ticket
			}
			one, two := watch(), watch()
			defer two.Close()
			a.releaseGate()
			select {
			case <-one.Ready():
			default:
				t.Fatal("first release did not wake the head")
			}
			first := one.Close().Signal
			require.NotNil(t, first)
			w.tick(t.Context())
			select {
			case <-two.Ready():
				t.Fatal("same seat offered twice")
			default:
			}
			b.releaseGate()
			require.Same(t, first, two.Close().Signal)
			for range 2 {
				holdAdmissionGate(t, p, "ck-1")
				first.Settled()
			}
		})
	}
}

func TestAdmissionConcGateRemovedRetry(t *testing.T) {
	mr, c := newTestGateRedis(t)
	m := domain.KeyMeta{UserID: 1, KeyID: 2, UserMaxConc: 4, KeyMaxConc: 4}
	a := newConcAuth(t, map[string]domain.KeyMeta{"key": m})
	a.SetInstancesProvider(fakeInstances(2))
	w := NewConcSyncWorker(a, c, "a", nil)
	level, ok := a.Acquire(m)
	require.True(t, ok)
	w.tick(t.Context())
	before := a.gate.cluster.Load()
	a.Delete("key")
	a.Release(m, level)
	failed, cancel := context.WithCancel(t.Context())
	cancel()
	w.tick(failed)
	require.Equal(t, int64(1), w.errs.Load(), "zero report must use the same pipeline")
	require.Same(t, before, a.gate.cluster.Load())
	w.tick(t.Context())
	require.Zero(t, w.errs.Load())
	require.Equal(t, int64(1), before.keys[2].selfLast, "published view is immutable")
	for _, key := range []string{concUserPrefix + "1", concKeyPrefix + "2"} {
		raw, err := c.HGet(t.Context(), key, "a").Result()
		require.NoError(t, err)
		require.Regexp(t, `^0 \d+$`, raw)
	}
	base := mr.CommandCount()
	w.tick(t.Context())
	require.Equal(t, base, mr.CommandCount())
}

// share 公式矩阵：floor / max(1) / N=1 恒等。
func TestShareFormulaMatrix(t *testing.T) {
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
func TestShareDynamicNInflightInheritance(t *testing.T) {
	a := newConcAuth(t, map[string]domain.KeyMeta{
		"h": {KeyID: 1, UserID: 1, UserMaxConc: 9},
	})
	g := a.gate
	n := &dynN{}
	n.v.Store(3)
	g.SetInstancesProvider(n)
	m := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 9}

	for range 3 { // N=3 share=3：占满 fast-path 份额
		lvl, ok := g.acquire(m)
		require.True(t, ok)
		require.Equal(t, 1, lvl)
	}
	// 超份额、无视图 → fail-open 全额本地（4..9 ≤ 9 放行）
	for range 6 {
		lvl, ok := g.acquire(m)
		require.True(t, ok, "fail-open 全额本地判定放行")
		require.Equal(t, 1, lvl)
	}
	_, ok := g.acquire(m)
	require.False(t, ok, "真上限 9 兜底：第 10 笔拒绝")

	// N→1 即时生效：share=limit=9，但真上限兜底不变（在途 9 继承，全拒）
	n.v.Store(1)
	for range 2 {
		_, ok := g.acquire(m)
		require.False(t, ok, "在途继承：满载时 N 切换不放行")
	}
	require.Equal(t, int64(9), g.store.Load().users[1].Load(), "在途计数不受 N 切换影响")

	// 释放 6 笔 → 在途 3；N→3：share=3 恰满，超份额借位经新鲜单实例视图
	// （effective≈L_now）放行至真上限
	for range 6 {
		g.release(m, 1)
	}
	g.cluster.Store(&clusterView{users: map[int64]concSnap{1: {total: 3, selfLast: 3, at: time.Now()}}})
	lvl, ok := g.acquire(m)
	require.True(t, ok, "超份额借位：effective=3−3+4=4 < 9")
	g.release(m, lvl)
}

// 视图判定边界：total−selfLast+L_now 公式两侧、无视图/条目缺失/视图陈旧
// fail-open 全额本地。
func TestClusterViewJudgmentBoundaries(t *testing.T) {
	g := newConcurrencyGate(nil, true)

	// 无视图：fail-open 全额本地（lnow ≤ limit 放行 / > limit 拒绝）
	require.True(t, g.concAllows(false, 1, 6, 6))
	require.False(t, g.concAllows(false, 1, 6, 7))

	stale := time.Now().Add(-concViewStale - time.Second)
	fresh := map[int64]concSnap{1: {total: 7, selfLast: 3, at: time.Now()}}
	aged := map[int64]concSnap{1: {total: 7, selfLast: 3, at: stale}}

	// 新鲜视图：effective = 7−3+L_now
	g.cluster.Store(&clusterView{users: fresh, keys: map[int64]concSnap{}})
	require.True(t, g.concAllows(false, 1, 6, 1), "effective=5 < 6 放行")
	require.True(t, g.concAllows(false, 1, 6, 0), "effective=4 < 6 放行")
	require.False(t, g.concAllows(false, 1, 6, 2), "effective=6 ≥ 6 拒绝")
	// 条目缺失（他对象有视图、本对象无）→ fail-open
	require.True(t, g.concAllows(false, 99, 6, 6), "缺失条目全额本地")
	require.False(t, g.concAllows(false, 99, 6, 7))
	// 视图陈旧 → fail-open（不采信旧聚合）
	g.cluster.Store(&clusterView{users: aged, keys: map[int64]concSnap{}})
	require.True(t, g.concAllows(false, 1, 6, 6), "陈旧视图全额本地（非对账判定）")
	require.False(t, g.concAllows(false, 1, 6, 7))
	// key 层同款
	require.True(t, g.concAllows(true, 1, 4, 4))
	require.False(t, g.concAllows(true, 1, 4, 5))
}

// 对账聚合：陈旧字段剔除（ts 早于 now−4s 不计入）+ selfLast 取本次上报值。
// 同步直调 tick（确定性，无时钟推进依赖）；ghost 字段用回填 ts 直写 HASH。
func TestConcAggregationFreshnessAndSelfLast(t *testing.T) {
	_, c := newTestGateRedis(t)
	meta := domain.KeyMeta{KeyID: 7, UserID: 7, KeyMaxConc: 10}
	a := newConcAuth(t, map[string]domain.KeyMeta{"k": meta})
	g := a.gate
	w := NewConcSyncWorker(a, c, "inst-self", nil)

	// 他实例新鲜字段 + 幽灵陈旧字段（ts 回填 5s 前）直写 HASH
	nowMS := time.Now().UnixMilli()
	require.NoError(t, c.HSet(context.Background(), concKeyPrefix+"7",
		"inst-other", strconv.FormatInt(3, 10)+" "+strconv.FormatInt(nowMS, 10)).Err())
	require.NoError(t, c.HSet(context.Background(), concKeyPrefix+"7",
		"ghost", strconv.FormatInt(9, 10)+" "+strconv.FormatInt(nowMS-int64((concFieldStale+time.Second)/time.Millisecond), 10)).Err())

	// 本地在途 2（受限层级在途 > 0 才上报）→ 本实例字段入聚合
	g.store.Load().keys[7].Store(2)
	w.tick(context.Background())

	cv := g.cluster.Load()
	require.NotNil(t, cv, "tick 后视图换入")
	snap, ok := cv.keys[7]
	require.True(t, ok)
	require.Equal(t, int64(3+2), snap.total, "新鲜字段求和（自身 2 + 他实例 3），幽灵 9 陈旧剔除")
	require.Equal(t, int64(2), snap.selfLast, "selfLast = 本次上报值（精化基准）")

	// 判定精化端到端：N=2 share=5，L_now=3 → effective=3−2+3=4 < 10 放行；
	// 推到真上限边缘 → effective=5−2+10=13 ≥ 10 拒绝
	g.SetInstancesProvider(fakeInstances(2))
	lvl, okAq := g.acquire(domain.KeyMeta{KeyID: 7, UserID: 7, KeyMaxConc: 10})
	require.True(t, okAq)
	require.Equal(t, 3, lvl, "user 排行位恒置 + key 位（UserMaxConc=0 不限流仍计数）")
	g.store.Load().keys[7].Store(9) // 推到真上限边缘
	lvl2, okAq2 := g.acquire(domain.KeyMeta{KeyID: 7, UserID: 7, KeyMaxConc: 10})
	require.False(t, okAq2, "effective=5−2+10=13 ≥ 10 拒绝")
	require.Zero(t, lvl2)
	require.Equal(t, int64(9), g.store.Load().keys[7].Load(), "拒绝笔回滚净零")
}

// 对账收敛：fast-path 占用 ≤1 tick 出现在视图；绝对值覆盖写杀漂移；EXPIRE 续期。
func TestConcReconciliationConverges(t *testing.T) {
	mr, c := newTestGateRedis(t)
	meta := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 8}
	a := newConcAuth(t, map[string]domain.KeyMeta{"h": meta})
	g := a.gate
	g.SetInstancesProvider(fakeInstances(2))
	w := NewConcSyncWorker(a, c, "inst-a", nil)

	ctx := context.Background()
	_, ok := g.acquire(meta)
	require.True(t, ok)
	w.tick(ctx) // 同步一 tick：占用即出现在视图（≤1 tick 收敛）
	cv := g.cluster.Load()
	require.NotNil(t, cv)
	require.Equal(t, int64(1), cv.users[1].selfLast, "在途 1 上报")
	require.GreaterOrEqual(t, cv.users[1].total, int64(1))

	// 绝对值覆盖写：再占 3 笔 → 下个 tick selfLast=4（非增量累加 1+3）
	for range 3 {
		if _, ok := g.acquire(meta); !ok {
			t.Fatal("acquire 应成功")
		}
	}
	w.tick(ctx)
	cv = g.cluster.Load()
	require.Equal(t, int64(4), cv.users[1].selfLast, "每 tick 绝对值覆盖写（杀漂移）")

	// EXPIRE 续期：键带 TTL；worker 停摆 + FastForward 过期窗 → 键自灭（防遗弃累积）
	ttl, err := c.TTL(ctx, concUserPrefix+"1").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, 15*time.Second, "EXPIRE 16s 已续期")
	raw, err := c.HGet(ctx, concUserPrefix+"1", "inst-a").Result()
	require.NoError(t, err)
	require.Regexp(t, `^4 \d{13}$`, raw, "value 形如 \"<L> <unixmilli>\"")
	mr.FastForward(concKeyTTL + time.Second)
	cnt, err := c.Exists(ctx, concUserPrefix+"1").Result()
	require.NoError(t, err)
	require.Zero(t, cnt, "全体消亡后键 EXPIRE 自灭")
}

// fail-open 结构性质（spec §1.4/验收 §3）：miniredis 关闭 → tick 失败（errs
// 为确定性信号）、视图冻结不换入 → 陈旧后自动退化全额放行（真上限内无 429 风暴）；
// 同端口恢复 → ≤ 数 tick 换入新视图回归共识。
func TestConcFailOpenOnRedisOutageAndRecover(t *testing.T) {
	mr := miniredis.NewMiniRedis()
	require.NoError(t, mr.StartAddr("127.0.0.1:0"))
	t.Cleanup(func() { mr.Close() })
	c, err := redisx.Open(redisx.Options{Addr: mr.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = redisx.Close(c) })

	meta := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 6} // N=2 → share 3
	a := newConcAuth(t, map[string]domain.KeyMeta{"h": meta})
	g := a.gate
	g.SetInstancesProvider(fakeInstances(2))
	w := NewConcSyncWorker(a, c, "inst-a", nil)
	require.NoError(t, w.Start(t.Context()))
	t.Cleanup(func() { _ = w.Close(context.Background()) })

	m := meta
	lvl1, ok := g.acquire(m)
	require.True(t, ok)
	lvl2, ok := g.acquire(m)
	require.True(t, ok)
	lvl3, ok := g.acquire(m)
	require.True(t, ok)
	require.Eventually(t, func() bool { // ≤1 tick：份额内占用进入视图
		cv := g.cluster.Load()
		return cv != nil && time.Since(cv.users[1].at) < concViewStale
	}, 3*time.Second, 10*time.Millisecond, "视图建立")

	borrowed, ok := g.acquire(m)
	require.True(t, ok, "超份额借位：effective=3−3+4=4 < 6")

	addr := mr.Addr() // Close 后不可读，先取
	mr.Close()
	// 冻结证明：连续两个失败 tick 之间视图指针不变（确定性信号，无 sleep）
	errs1 := w.errs.Load()
	require.Eventually(t, func() bool { return w.errs.Load() >= errs1+1 },
		8*time.Second, 20*time.Millisecond, "tick 失败可观测（冻结语义进入）")
	vFrozen := g.cluster.Load()
	errs2 := w.errs.Load()
	require.Eventually(t, func() bool { return w.errs.Load() >= errs2+1 },
		8*time.Second, 20*time.Millisecond, "第二个失败 tick")
	require.Same(t, vFrozen, g.cluster.Load(), "故障期视图冻结（不换入新快照）")

	// 手工老化冻结视图（模拟 4s 真实时钟流逝——不 sleep）
	aged := *vFrozen
	agedUsers := make(map[int64]concSnap, len(aged.users))
	for uid, s := range aged.users {
		s.at = time.Now().Add(-concViewStale - time.Second)
		agedUsers[uid] = s
	}
	aged.users = agedUsers
	g.cluster.Store(&aged)

	// 陈旧 → fail-open 全额本地：真上限 6 内继续放行（无 429 风暴），第 7 笔拒绝
	lvl5, ok := g.acquire(m)
	require.True(t, ok, "fail-open 全额放行（5 ≤ 6）")
	lvl6, ok2 := g.acquire(m)
	require.True(t, ok2, "fail-open 全额放行（6 ≤ 6）")
	lvl7, ok3 := g.acquire(m)
	require.False(t, ok3, "真上限兜底：7 > 6 拒绝")
	require.Zero(t, lvl7)
	g.release(m, borrowed)
	g.release(m, lvl5)
	g.release(m, lvl6)
	require.Equal(t, int64(3), g.store.Load().users[1].Load(), "回到持 3 笔基态")

	// 同端口重启 → 连接池自动重连，≤数 tick 换入新视图回归共识
	restarted := miniredis.NewMiniRedis()
	require.NoError(t, restarted.StartAddr(addr))
	t.Cleanup(func() { restarted.Close() })
	require.Eventually(t, func() bool {
		cv := g.cluster.Load()
		return cv != nil && cv != &aged && time.Since(cv.users[1].at) < concViewStale
	}, 8*time.Second, 10*time.Millisecond, "恢复后新视图换入")
	require.Eventually(t, func() bool { // 绝对值覆盖写收敛到当前在途 3
		return g.cluster.Load().users[1].selfLast == 3
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(0), w.errs.Load(), "成功 tick 清错误态")

	// 共识回归实证：他实例报 3 → 聚合 6 → 第 4 笔借位被拒（不再 fail-open 放行）
	require.NoError(t, c.HSet(context.Background(), concUserPrefix+"1",
		"inst-b", "3 "+strconv.FormatInt(time.Now().UnixMilli(), 10)).Err())
	require.Eventually(t, func() bool { return g.cluster.Load().users[1].total == 6 },
		3*time.Second, 10*time.Millisecond, "他实例字段进聚合")
	_, ok = g.acquire(m)
	require.False(t, ok, "effective=6−3+4=7 ≥ 6 借位被拒（共识恢复）")
	g.release(m, lvl1)
	g.release(m, lvl2)
	g.release(m, lvl3)
}

// release 形状：release/两步回滚路径零 Redis 命令； 回滚净零不变量在
// 份额配置下保持；位掩码契约不变。
func TestConcReleaseShapeAndRollbackNetZero(t *testing.T) {
	mr, c := newTestGateRedis(t)
	meta := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 4, KeyMaxConc: 1}
	a := newConcAuth(t, map[string]domain.KeyMeta{"h": meta})
	g := a.gate
	g.SetInstancesProvider(fakeInstances(2)) // user share 2 / key share 1
	NewConcSyncWorker(a, c, "inst-a", nil)   // 客户端在场但未启动：请求路径零命令

	base := mr.CommandCount()
	lvl1, ok := g.acquire(meta)
	require.True(t, ok)
	require.Equal(t, 3, lvl1)

	// 第 2 笔：user 层份额内（2≤2）；key 层超份额（casInc(1) 失败）→ 无视图
	// fail-open → concAllows(2≤1=false) → 两步回滚
	lvl2, ok := g.acquire(meta)
	require.False(t, ok)
	require.Zero(t, lvl2)
	snap := g.store.Load()
	require.Equal(t, int64(1), snap.users[1].Load(), "user 计数复原（2→1）")
	require.Equal(t, int64(1), snap.keys[1].Load(), "key 计数不动")

	g.release(meta, lvl1)
	require.Zero(t, snap.keys[1].Load(), "release 位掩码减")
	require.Zero(t, g.store.Load().users[1].Load(), "release 净零")
	require.Zero(t, mr.CommandCount()-base, "release/回滚路径零 Redis 命令")
}

// worker 生命周期契约：nil client Start 安全 no-op（无视图=全额本地）；未 Start
// Close 安全；Start/Close 幂等。
func TestConcWorkerLifecycle(t *testing.T) {
	a := newConcAuth(t, map[string]domain.KeyMeta{
		"h": {KeyID: 1, UserID: 1, UserMaxConc: 2},
	})
	wNil := NewConcSyncWorker(a, nil, "inst-nil", nil)
	require.NoError(t, wNil.Start(t.Context()), "nil client Start no-op")
	require.NoError(t, wNil.Close(context.Background()))
	require.Nil(t, a.gate.cluster.Load(), "nil client 恒无视图")

	_, c := newTestGateRedis(t)
	w := NewConcSyncWorker(a, c, "inst-a", nil)
	require.NoError(t, w.Close(context.Background()), "未 Start Close 安全")
	require.NoError(t, w.Start(t.Context()))
	require.NoError(t, w.Start(t.Context()), "Start 幂等")
	require.Equal(t, "conc-sync", w.Name())
	a.gate.store.Load().users[1].Store(1)
	require.Eventually(t, func() bool {
		cv := a.gate.cluster.Load()
		return cv != nil && cv.users[1].selfLast == 1
	}, 3*time.Second, 10*time.Millisecond, "循环在跑（≤数 tick 出视图）")
	require.NoError(t, w.Close(context.Background()))
	require.NoError(t, w.Close(context.Background()), "Close 幂等")
}

// Stats 观测（spec conc-sync-ops-stats）：正常 tick → ok=true+条目数正确；
// Redis 断连 → 连续失败增长 + ok=false（fail-open 静默退化的运维面唯一痕迹）。
func TestConcWorkerStats(t *testing.T) {
	mr, c := newTestGateRedis(t)
	meta := domain.KeyMeta{KeyID: 1, UserID: 1, UserMaxConc: 4, HasQuota: true, Quota: 100}
	a := newConcAuth(t, map[string]domain.KeyMeta{"h": meta})
	g := a.gate
	g.SetInstancesProvider(fakeInstances(2))
	w := NewConcSyncWorker(a, c, "inst-a", nil)

	// 尚无视图：ok=true（未失败）、entries=0
	st := w.Stats().(concSyncStats)
	require.True(t, st.LastTickOk)
	require.Zero(t, st.ConsecutiveErrors)
	require.Zero(t, st.TrackedEntries)

	// 一次成功 tick：user 层受限在途上报 → 条目数 1；成功归零错误态
	lvl, ok := g.acquire(meta)
	require.True(t, ok)
	require.Equal(t, 1, lvl) // meta 无 KeyMaxConc → 仅 user 位
	w.tick(context.Background())
	st = w.Stats().(concSyncStats)
	require.True(t, st.LastTickOk)
	require.Zero(t, st.ConsecutiveErrors)
	require.Equal(t, int64(1), st.TrackedEntries)

	// Redis 断连：冻结旧视图（entries 不变）+ 错误态可见
	mr.Close()
	w.tick(context.Background())
	st = w.Stats().(concSyncStats)
	require.False(t, st.LastTickOk)
	require.Equal(t, int64(1), st.ConsecutiveErrors)
	require.Equal(t, int64(1), st.TrackedEntries)
}

// BenchmarkConcCollectAllocs collect 的每 tick 分配（5000 键、5% 置在途=3）：
// 旧实现浅拷全表 []KeyMeta（~400KB/tick @5000 键）+ 全尺寸 seenU/targets；
// 新实现零表拷贝、seenU 惰性小尺寸、targets 复用。零在途恒走 empty-targets
// 空形态，故播种在途后才度量真实 targets 路径。
func BenchmarkConcCollectAllocs(b *testing.B) {
	keys := make(map[string]domain.KeyMeta, 5000)
	for i := range 5000 {
		keys["ck-"+strconv.Itoa(i)] = domain.KeyMeta{
			KeyID: int64(i + 1), UserID: int64(i/5 + 1),
			KeyMaxConc: 8, UserMaxConc: 16,
		}
	}
	a := NewAuth(noopKeyLoader{keys: keys}, noopUserLoader{}, nil, nil, true)
	if err := a.Reload(context.Background()); err != nil {
		b.Fatal(err)
	}
	w := NewConcSyncWorker(a, nil, "inst", nil)
	snap := a.gate.store.Load()
	for i := range 250 {
		if c, ok := snap.keys[int64(i+1)]; ok && c != nil {
			c.Store(3)
		}
		if u, ok := snap.users[int64(i/5+1)]; ok && u != nil {
			u.Store(3)
		}
	}
	b.ReportAllocs()
	// 形态钉：250 key + 50 user targets，空形态回归即炸。
	if got := len(w.collect()); got != 300 {
		b.Fatalf("targets shape regressed: got %d, want 300", got)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = w.collect()
	}
}
