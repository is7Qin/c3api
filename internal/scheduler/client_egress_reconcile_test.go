// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/pkg/egressapi"
)

func TestMultiEgressReconcileBPSClients(t *testing.T) {
	pool, table := newFakeEgressPool(), newRecordingResources()
	cfg := testCfg()
	cfg.Egress, cfg.ClientResources = pool, table
	a := threeEgresses(bpsAcc(1, 4))
	a.Proxy.Enabled = false
	alias := *a.AdditionalProxies[0]
	alias.ID = 10
	a.AdditionalProxyIDs = append(a.AdditionalProxyIDs, alias.ID)
	a.AdditionalProxies = append(a.AdditionalProxies, &alias)
	ordinary := acc(2, tpl(2, domain.FormatOpenAIChat, []string{"m"}), 4)
	ordinary.Ext = bpsAcc(2, 4).Ext // stale extension must not override the template
	disabled := bpsAcc(3, 4)
	disabled.Proxy, disabled.ProxyID = a.Proxy, a.ProxyID
	loader := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{10: {a, ordinary}}),
		ungrouped: []*domain.Account{disabled, bpsAcc(4, 4)}}
	newSchedWithCfg(t, cfg, loader)
	get := func(id int64) domain.AccountResourceDirective {
		d, ok := retainedDirective(table.batch(0), id)
		require.True(t, ok)
		return d
	}
	d := get(1)
	require.Len(t, d.Keep, 3, "auxiliary direct remains retained")
	require.Len(t, d.BPSClients, 2, "exclude disabled, duplicate and auxiliary exits")
	for i, p := range a.AdditionalProxies[:2] {
		require.Same(t, pool.For(p.EgressSpec()), d.BPSClients[i])
	}
	require.Empty(t, get(2).BPSClients)
	require.Empty(t, get(3).BPSClients)
	require.Len(t, get(4).BPSClients, 1)
	require.Same(t, pool.Direct(), get(4).BPSClients[0])
}

func TestMultiEgressReconcile(t *testing.T) {
	pool, table := newFakeEgressPool(), newRecordingResources(1)
	cfg := testCfg()
	cfg.Egress, cfg.ClientResources = pool, table
	a := multiEgressAccount(t)
	loader := newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {a}})
	s := newSchedWithCfg(t, cfg, loader)
	direct := domain.EgressResourceKey{}
	k7 := domain.EgressResourceKey(proxySpec("socks5", "10.1.2.3", 1080, "u", "p").Key())
	k8 := domain.EgressResourceKey(proxySpec("http", "p8.example", 3128, "", "").Key())
	k9 := domain.EgressResourceKey(proxySpec("http", "p9.example", 3128, "", "").Key())
	require.Len(t, table.batch(0).Directives, 1)
	d := table.batch(0).Directives[0]
	require.ElementsMatch(t, []domain.EgressResourceKey{direct, k7, k9}, keepKeys(d))
	require.True(t, d.PrimaryOK)
	require.Equal(t, k7, d.Primary)
	require.Equal(t, int64(13), d.IdentityRevision)
	require.Equal(t, int64(12), d.FailureEpoch)
	require.Equal(t, int64(11), d.BPSAuthEpoch)
	require.Equal(t, 2, pool.Size())

	before := s.View().static.byID[1]
	changed := multiEgressAccount(t)
	changed.AdditionalProxies[0].Enabled = true
	loader.set(10, []*domain.Account{changed})
	s.InvalidateGroups([]int64{10})
	s.compileOnce()
	after := s.View().static.byID[1]
	require.Same(t, before.runtime, after.runtime)
	require.Same(t, after, s.View().static.groups[20].accounts[0])
	require.True(t, after.static.Load().routable)
	require.NotEqual(t, planKeyOf(before.static.Load()), planKeyOf(after.static.Load()))
	require.ElementsMatch(t, []domain.EgressResourceKey{direct, k7, k8, k9}, keepKeys(table.batch(1).Directives[0]))
	require.Equal(t, 3, pool.Size())

	// 只移除一个组的引用，重派生另一组叶时不能丢失成员。
	loader.set(10, nil)
	s.InvalidateGroups([]int64{10})
	require.ElementsMatch(t, []domain.EgressResourceKey{direct, k7, k8, k9}, keepKeys(table.batch(2).Directives[0]))
	require.Equal(t, 3, pool.Size())
	loader.set(20, []*domain.Account{a})
	s.InvalidateGroups([]int64{20})
	require.Equal(t, 2, pool.Size(), "组级重载也要摘除不再生效的规格")
	require.ElementsMatch(t, []domain.EgressResourceKey{direct, k7, k9}, keepKeys(d), "旧批次不变")
}

func TestMultiEgressRetainedSince(t *testing.T) {
	// X 与 Y 共享 A；表从未为它们创建条目。99 是静默轮需要回收的迟到资源。
	table := newRecordingResources(99)
	cfg := testCfg()
	cfg.Egress, cfg.ClientResources = newFakeEgressPool(), table
	x := multiEgressAccount(t)
	a, b := x.Proxy, x.AdditionalProxies[1]
	y := proxyAcc(t, 2, x.Template, a)
	loader := newMemLoader(map[int64][]*domain.Account{10: {x, y}})
	s := newSchedWithCfg(t, cfg, loader)
	ka, kb := domain.EgressResourceKey(a.EgressSpec().Key()), domain.EgressResourceKey(b.EgressSpec().Key())
	direct := domain.EgressResourceKey{}
	retained := func(batch domain.ResourceBatch, id int64) domain.AccountResourceDirective {
		t.Helper()
		d, ok := retainedDirective(batch, id)
		require.True(t, ok, "batch %d missing account %d", batch.Gen, id)
		return d
	}
	first := table.batch(0)
	require.NotZero(t, first.Gen)
	firstX := retained(first, x.ID)

	// 两次组更新之间不发布路由；区间取决于签发顺序而非路由是否生效。
	onlyB := *x
	onlyB.ProxyID, onlyB.Proxy = &b.ID, b
	onlyB.AdditionalProxyIDs, onlyB.AdditionalProxies = nil, nil
	loader.set(10, []*domain.Account{&onlyB, y})
	s.InvalidateGroups([]int64{10})
	withdrawn := retained(table.batch(1), x.ID)
	_, kept := withdrawn.RetainedSince(ka)
	require.False(t, kept)
	require.Equal(t, []domain.RetainedEgress{{Key: kb, Since: first.Gen}, {Since: first.Gen}}, withdrawn.Keep)

	ba := onlyB
	ba.AdditionalProxyIDs, ba.AdditionalProxies = []int64{a.ID}, []*domain.Proxy{a}
	loader.set(10, []*domain.Account{&ba, y})
	s.InvalidateGroups([]int64{10})
	restored := table.batch(2)
	xNow := retained(restored, x.ID)
	require.Equal(t, kb, xNow.Primary)
	sinceB, ok := xNow.RetainedSince(kb)
	require.True(t, ok)
	require.Equal(t, first.Gen, sinceB)
	sinceYA, ok := retained(restored, y.ID).RetainedSince(ka)
	require.True(t, ok)
	require.Equal(t, first.Gen, sinceYA)
	sinceXA, ok := xNow.RetainedSince(ka)
	require.True(t, ok)
	require.Equal(t, restored.Gen, sinceXA)
	sinceDirect, ok := xNow.RetainedSince(direct)
	require.True(t, ok)
	require.Equal(t, first.Gen, sinceDirect)

	// 同配置全量重载，再用静默轮重发同一份全集，旧批次的顺序与区间都不变。
	c := loader.probeCounts()
	s.stalenessProbe = func(context.Context) (compileProbeCounts, error) { return c, nil }
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
	require.True(t, s.publishedViewWhole())
	before := s.View()
	s.backstopTick(t.Context())
	require.Same(t, before, s.View())
	require.Nil(t, s.publisher.pending, "静默轮只重发资源指令，不暂存路由")
	require.Equal(t, []int64{99}, table.deleted(4))
	for _, i := range []int{2, 3, 4} {
		require.Equal(t, []domain.RetainedEgress{{Key: kb, Since: first.Gen}, {Key: ka, Since: restored.Gen}, {Since: first.Gen}}, retained(table.batch(i), x.ID).Keep)
	}

	loader.set(10, []*domain.Account{y})
	require.NoError(t, s.InvalidateAllSync())
	require.Contains(t, table.deleted(5), x.ID)
	loader.set(10, []*domain.Account{&ba, y})
	require.NoError(t, s.InvalidateAllSync())
	readded := table.batch(6)
	require.Equal(t, []domain.RetainedEgress{{Key: kb, Since: readded.Gen}, {Key: ka, Since: readded.Gen}, {Since: readded.Gen}}, retained(readded, x.ID).Keep)
	require.Equal(t, []domain.RetainedEgress{{Key: ka, Since: first.Gen}, {Since: first.Gen}}, retained(readded, y.ID).Keep)
	require.Equal(t, []domain.RetainedEgress{{Key: ka, Since: first.Gen}, {Key: kb, Since: first.Gen}, {Since: first.Gen}}, firstX.Keep)
}

// 静态叶与池在计时外解析。每次完整重建 1000 账号全集并签发，不复用静默轮的已签发输入。
func BenchmarkResourceBatch(b *testing.B) {
	for _, n := range []int{1, 3, 16} {
		a := acc(1, egressTestTpl(), 1)
		a.Proxy = egressTestProxy()
		a.ProxyID = &a.Proxy.ID
		for i := 1; i < n; i++ {
			px := egressTestProxy()
			px.ID += int64(i)
			px.Port += i
			a.AdditionalProxyIDs = append(a.AdditionalProxyIDs, px.ID)
			a.AdditionalProxies = append(a.AdditionalProxies, px)
		}
		rows := make([]*domain.Account, 1000)
		for i := range rows {
			row := *a
			row.ID = int64(i + 1)
			rows[i] = &row
		}
		pool := newFakeEgressPool()
		_, byID, err := buildSnapshots(map[int64][]*domain.Account{10: rows}, nil, pool, newTemplateDigestCache())
		require.NoError(b, err)
		for _, mode := range []string{"cold", "repeat"} {
			b.Run(mode+"/"+strconv.Itoa(n), func(b *testing.B) {
				var r accountRuntime
				if mode == "repeat" {
					_, err := r.fullLocked(byID, nil, pool, nil)
					require.NoError(b, err)
				}
				b.ReportAllocs()
				for b.Loop() {
					if mode == "cold" {
						r.gen, r.universe = 0, nil
					}
					cfg, err := r.fullLocked(byID, nil, pool, nil)
					if err != nil || len(cfg.batch.Directives) != len(rows) || len(cfg.batch.Directives[0].Keep) != n+1 {
						b.Fatal("incomplete resource batch", err)
					}
				}
			})
		}
	}
}

func TestMultiEgressReconcileAliases(t *testing.T) {
	pool, table := newFakeEgressPool(), newRecordingResources(1)
	cfg := testCfg()
	cfg.Egress, cfg.ClientResources = pool, table
	a := multiEgressAccount(t)
	alias := *a.Proxy
	alias.ID = 9
	a.AdditionalProxies[1] = &alias
	loader := newMemLoader(map[int64][]*domain.Account{10: {a}})
	s := newSchedWithCfg(t, cfg, loader)
	shared := pool.For(proxySpec("socks5", "10.1.2.3", 1080, "u", "p"))
	key := domain.EgressResourceKey(shared.Spec.Key())
	require.Equal(t, []domain.EgressResourceKey{key, {}}, keepKeys(table.batch(0).Directives[0]))
	require.Equal(t, 1, pool.Size())
	set := s.View().static.byID[1].static.Load().egressSet
	require.Len(t, set.members, 3)
	require.Equal(t, []int{0}, set.active)
	require.Equal(t, int64(7), set.members[0].id)
	require.Equal(t, int64(9), set.members[2].id)
	require.True(t, set.members[2].available, "后置同规格 ID 仍可核对旧硬绑定")
	require.Equal(t, key, set.members[2].key)
	require.Same(t, shared, set.members[2].client)

	changed := multiEgressAccount(t)
	changed.Proxy.Enabled = false
	changed.AdditionalProxies[1] = &alias
	changed.IdentityRevision, changed.FailureEpoch, changed.BPSAuthEpoch = 14, 15, 12
	loader.set(10, []*domain.Account{changed})
	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
	next := s.View().static.byID[1].static.Load().egressSet
	require.Equal(t, []int{2}, next.active)
	require.Equal(t, key, next.members[0].key)
	require.False(t, next.members[0].available, "旧 ID 7 不因同规格的 9 可用而恢复")
	require.True(t, set.members[0].available, "旧快照不可变")
	sel, err := s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.NoError(t, err)
	require.Equal(t, new(int64(9)), sel.ProxyID)
	require.Same(t, shared, sel.Egress)
	sel.Handle.Release()
	d := table.batch(1).Directives[0]
	require.True(t, d.PrimaryOK)
	require.Equal(t, key, d.Primary)
	require.Equal(t, int64(14), d.IdentityRevision)
	require.Equal(t, int64(15), d.FailureEpoch)
	require.Equal(t, int64(12), d.BPSAuthEpoch)
	firstGen := table.batch(0).Gen
	require.Equal(t, []domain.RetainedEgress{{Key: key, Since: firstGen}, {Since: firstGen}}, d.Keep, "代理别名和 K 变更不打断同一规格的区间")

	off := multiEgressAccount(t)
	off.Proxy.Enabled, off.AdditionalProxies[1].Enabled = false, false
	loader.set(10, []*domain.Account{off})
	s.InvalidateGroups([]int64{10})
	s.compileOnce()
	_, err = s.Select(10, domain.FormatOpenAIChat, "gpt-4o")
	require.Error(t, err)
	require.Zero(t, pool.Size())
	require.Equal(t, []domain.EgressResourceKey{{}}, keepKeys(table.batch(2).Directives[0]))
	require.False(t, table.batch(2).Directives[0].PrimaryOK, "保留辅助直连并不授权业务直连")
}

func TestMultiEgressReconcilePrimaryAccess(t *testing.T) {
	pool := newFakeEgressPool()
	a := multiEgressAccount(t)
	a.Proxy = nil
	var r accountRuntime
	cfg, err := r.fullLocked(nil, []*domain.Account{a}, pool, nil)
	require.NoError(t, err)
	require.Len(t, cfg.batch.Directives, 1, "未编组账号不能因首项未展开而跳过尾项")
	d := cfg.batch.Directives[0]
	require.True(t, d.PrimaryOK)
	require.Equal(t, domain.EgressResourceKey(proxySpec("http", "p9.example", 3128, "", "").Key()), d.Primary)
	require.Equal(t, int64(11), d.BPSAuthEpoch)

	disabled := egressTestProxy()
	disabled.Enabled = false
	cfg, err = r.fullLocked(nil, []*domain.Account{proxyAcc(t, 1, a.Template, disabled)}, pool, nil)
	require.NoError(t, err)
	require.Len(t, cfg.batch.Directives, 1)
	d = cfg.batch.Directives[0]
	require.False(t, d.PrimaryOK)
	require.Equal(t, []domain.EgressResourceKey{{}}, keepKeys(d))

	cfg, err = r.fullLocked(nil, []*domain.Account{acc(1, a.Template, 4)}, nil, nil)
	require.NoError(t, err)
	d = cfg.batch.Directives[0]
	require.True(t, d.PrimaryOK)
	require.Zero(t, d.Primary)
}

type egressCloseCounter struct {
	http.RoundTripper
	closed int
}

func (c *egressCloseCounter) CloseIdleConnections() { c.closed++ }

func TestMultiEgressReconcileLastReference(t *testing.T) {
	pool := newFakeEgressPool()
	cfg := testCfg()
	cfg.Egress = pool
	a, b, ungrouped := multiEgressAccount(t), multiEgressAccount(t), multiEgressAccount(t)
	b.ID, ungrouped.ID = 2, 3
	loader := &universeLoader{
		memLoader: newMemLoader(map[int64][]*domain.Account{10: {a}, 20: {b}}),
		ungrouped: []*domain.Account{ungrouped},
	}
	shared := pool.For(proxySpec("http", "p9.example", 3128, "", ""))
	counter := &egressCloseCounter{}
	shared.HTTP().Transport = counter
	s := newSchedWithCfg(t, cfg, loader)
	for _, gid := range []int64{10, 20} {
		loader.set(gid, []*domain.Account{acc(gid/10, a.Template, 4)})
		s.InvalidateGroups([]int64{gid})
		require.Zero(t, counter.closed)
		require.Equal(t, 2, pool.Size())
	}
	require.NoError(t, s.InvalidateAllSync())
	require.Zero(t, counter.closed, "未编组尾项仍引用同一连接池")
	require.Same(t, shared, pool.For(shared.Spec))
	loader.setUngrouped(nil)
	require.NoError(t, s.InvalidateAllSync())
	require.Equal(t, 1, counter.closed)
	require.Zero(t, pool.Size())
}

// TestReloadReconcilesClientEgress 配置面回收的**接线**：每次全量 reload / 组级批重载
// 都把「账号全集 → 当前出口」翻译成**资源指令**交给传输资源表（§3.2 出口/transport
// 变更、§3.3b-1 职责边界）。
//
// 没有这条接线，ApplyBatch 就是死代码：资源可见性永远停在某一版，代理 CRUD 之后旧
// 摘要不会被摘。
func TestReloadReconcilesClientEgress(t *testing.T) {
	pool := newFakeEgressPool()
	px := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeSOCKS5, Host: "10.1.2.3", Port: 1080,
		Username: "u", Password: "p1", Enabled: true}
	tplA := tpl(1, domain.FormatOpenAIResponses, []string{"gpt-4o"})
	bound := proxyAcc(t, 1, tplA, px)
	direct := acc(2, tplA, 4)
	loader := newMemLoader(map[int64][]*domain.Account{10: {bound, direct}})

	// 表替身预置"已持有 1 与 2 的资源"：账号删除的指令只能由控制器差分得出。
	table := newRecordingResources(1, 2)
	cfg := testCfg()
	cfg.Egress = pool
	cfg.ClientResources = table
	s := newSchedWithCfg(t, cfg, loader)

	require.Equal(t, 1, table.count(), "全量 reload 必须触发一次配置面回收")

	keep1, ok := table.retained(0, 1)
	require.True(t, ok, "绑定代理的账号必须被保留")
	require.Equal(t, []domain.EgressResourceKey{domain.EgressResourceKey(proxySpec("socks5", "10.1.2.3", 1080, "u", "p1").Key()), {}},
		keep1, "保留键 = 当前出口摘要 + 直连（直连恒保留是控制器策略）")
	keep2, ok := table.retained(0, 2)
	require.True(t, ok)
	require.Equal(t, []domain.EgressResourceKey{{}}, keep2, "未绑定 = 只有直连键（零值摘要）")
	require.Empty(t, table.deleted(0), "全员在场的批次不点名删除")

	// 代理密码轮换（配置变更）：装载器像生产一样给出**新的**对象（新 Proxy 值 + 新账号），
	// 下一次 reload 的保留键就是新摘要——旧摘要不再被保留，该出口下的桶由表摘除。
	px2 := *px
	px2.Password = "p2"
	loader.set(10, []*domain.Account{proxyAcc(t, 1, tplA, &px2), direct})
	require.NoError(t, s.InvalidateAllSync())
	require.Equal(t, 2, table.count(), "重载必须再次下发指令")
	keep1, _ = table.retained(1, 1)
	require.Equal(t, domain.EgressResourceKey(proxySpec("socks5", "10.1.2.3", 1080, "u", "p2").Key()), keep1[0],
		"新配置的出口摘要（旧摘要不再出现 ⇒ 历史规格被摘除）")
	require.NotEqual(t, domain.EgressResourceKey(proxySpec("socks5", "10.1.2.3", 1080, "u", "p1").Key()), keep1[0])

	// 账号消失 ⇒ 控制器点名删除（含没有会话池的账号）。
	loader.set(10, []*domain.Account{direct})
	require.NoError(t, s.InvalidateAllSync())
	require.Equal(t, 3, table.count())
	require.Equal(t, []int64{1}, table.deleted(2), "被删除的账号由控制器点名 ResourceDelete")
	if _, ok := table.retained(2, 1); ok {
		require.FailNow(t, "已删除账号不得同时出现在保留指令里")
	}
	_, ok = table.retained(2, 2)
	require.True(t, ok, "仍存在的账号继续被保留")

	// 批次代号必须严格单调（锁内取号；传输资源表只接受更新的号）。
	require.Equal(t, []uint64{1, 2, 3}, table.gens(), "每次配置面回收取一个新号")
}

// universeLoader 在 memLoader 之上实现 AccountUniverseLoader：`ungrouped` 是**不在任何
// 组**的账号——生产里 GroupRepo.LoadGroupsAccountsFull 用同一次账号表扫描给出。
type universeLoader struct {
	*memLoader
	mu        sync.Mutex
	ungrouped []*domain.Account
	loadErr   error
}

func (l *universeLoader) LoadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	m, err := l.LoadGroupsAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.loadErr != nil {
		return nil, nil, l.loadErr
	}
	seen := make(map[int64]struct{})
	all := make([]*domain.Account, 0, len(m)+len(l.ungrouped))
	for _, accs := range m {
		for _, a := range accs {
			if _, ok := seen[a.ID]; ok {
				continue
			}
			seen[a.ID] = struct{}{}
			all = append(all, a)
		}
	}
	for _, a := range l.ungrouped {
		if _, ok := seen[a.ID]; ok {
			continue
		}
		seen[a.ID] = struct{}{}
		all = append(all, a)
	}
	return m, all, nil
}

func (l *universeLoader) setUngrouped(accs []*domain.Account) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ungrouped = accs
}

func TestMultiEgressLastMembershipRefresh(t *testing.T) {
	for _, mode := range []string{"ungroup-and-reorder", "delete", "read-failure"} {
		t.Run(mode, func(t *testing.T) {
			a := multiEgressAccount(t)
			a.Template.CredentialType = credential.TypeBPS
			loader := &universeLoader{memLoader: newMemLoader(map[int64][]*domain.Account{1: {a}})}
			pool, table := newFakeEgressPool(), newRecordingResources(a.ID)
			cfg := testCfg()
			cfg.Egress, cfg.ClientResources = pool, table
			probe := &fakeStalenessSource{snap: domain.CompileStaleness{Accounts: 1, Groups: 1, Templates: 1, Memberships: 1}}
			cfg.StalenessProbe = probe
			s := newSchedWithCfg(t, cfg, loader)
			first := table.batch(0).Directives[0]
			loader.set(1, nil)
			if mode != "delete" {
				next := multiEgressAccount(t)
				next.Template.CredentialType = credential.TypeBPS
				next.Proxy, next.AdditionalProxies[1] = next.AdditionalProxies[1], next.Proxy
				next.ProxyID, next.AdditionalProxyIDs[1] = &next.Proxy.ID, 7
				next.IdentityRevision++
				loader.setUngrouped([]*domain.Account{next})
			}
			if mode == "read-failure" {
				loader.loadErr = context.DeadlineExceeded
			}
			// No watermark gap at pre-read: only losing the last edge triggers the full scan.
			probe.snap.Memberships = 0
			// Full fallback bypasses the counting wrapper via LoadGroupsAccountsFull.
			groups := &countingLoader{inner: loader}
			s.loader = struct {
				Loader
				AccountUniverseLoader
			}{groups, loader}
			s.InvalidateGroups([]int64{1})
			require.Equal(t, 1, groups.loadsN(), "the missing last membership must be discovered by a group read")
			if mode == "read-failure" {
				require.True(t, s.reloadRequired)
				require.Equal(t, 1, table.count(), "no destructive partial resource batch")
				require.Equal(t, 2, pool.Size())
				loader.loadErr = nil
				s.backstopTick(t.Context())
			}
			s.compileOnce()
			require.NotContains(t, s.View().static.byID, a.ID)
			require.Equal(t, 2, table.count())
			require.Len(t, table.batch(1).Directives, 1)
			d := table.batch(1).Directives[0]
			require.Equal(t, a.ID, d.AccountID)
			if mode == "delete" {
				require.Equal(t, domain.ResourceDelete, d.Action)
				require.Zero(t, pool.Size())
				return
			}
			require.Equal(t, domain.ResourceRetain, d.Action)
			require.EqualValues(t, 14, d.IdentityRevision)
			require.EqualValues(t, 11, d.BPSAuthEpoch)
			require.True(t, d.PrimaryOK)
			require.Equal(t, []domain.EgressResourceKey{first.Keep[1].Key, first.Primary, {}}, keepKeys(d))
			require.Equal(t, first.Keep[1].Key, d.Primary)
			require.Equal(t, 2, pool.Size())
			s.backstopTick(t.Context())
			require.Equal(t, 2, table.count(), "quiet backstop, no future write needed")
		})
	}
}

// TestReconcileCoversUngroupedAccounts 配置面的输入是**账号全集**：未编组账号不进路由
// 根（无组即无 route），但仍是账号全集的一部分——不给它们登记资源可见性，每次 reload
// 都会把管理面 usage 刚建的条目/桶摘掉。没有会话池的账号（K=0）同样在集合里。
//
// 最后一组移除时按全集确认账号仍存在；不涉及移除的普通组级增量不重扫账号表。
func TestReconcileCoversUngroupedAccounts(t *testing.T) {
	pool := newFakeEgressPool()
	tplCodex := tpl(1, domain.FormatOpenAIResponses, []string{"gpt-5"})
	tplCodex.CredentialType = credential.TypeCodexOAuth
	grouped := acc(1, tplCodex, 0)   // K=0 ⇒ 没有会话池
	ungrouped := acc(2, tplCodex, 0) // 不在任何组
	loader := &universeLoader{
		memLoader: newMemLoader(map[int64][]*domain.Account{10: {grouped}}),
		ungrouped: []*domain.Account{ungrouped},
	}

	table := newRecordingResources(1, 2)
	cfg := testCfg()
	cfg.Egress = pool
	cfg.ClientResources = table
	s := newSchedWithCfg(t, cfg, loader)

	require.Equal(t, 1, table.count())
	_, ok := table.retained(0, 1)
	require.True(t, ok, "组内账号（K=0，没有池）在账号全集里")
	_, ok = table.retained(0, 2)
	require.True(t, ok, "未编组账号也在账号全集里")

	// 账号 1 从组里消失，但仍在账号全集 ⇒ 资源保留。
	loader.set(10, nil)
	loader.setUngrouped([]*domain.Account{grouped, ungrouped})
	s.InvalidateGroups([]int64{10})
	require.Equal(t, 2, table.count())
	_, ok = table.retained(1, 1)
	require.True(t, ok, "离开组 ≠ 账号移除：资源仍按全集保留")
	_, ok = table.retained(1, 2)
	require.True(t, ok, "组级路径仍保留未编组账号（基线）")
	require.Empty(t, table.deleted(1))

	// 未编组账号的删除同样只能由下一次全量装载发现（组级路径不重扫账号表）。
	loader.setUngrouped(nil)
	s.InvalidateGroups([]int64{10})
	require.Equal(t, 3, table.count())
	_, ok = table.retained(2, 2)
	require.True(t, ok, "组级路径不重扫账号表：基线保留（已披露边界）")
	require.NoError(t, s.InvalidateAllSync())
	require.Equal(t, 4, table.count())
	got := table.deleted(3)
	require.ElementsMatch(t, []int64{1, 2}, got,
		"全量装载发现账号已从组与全集消失 ⇒ 控制器点名删除两者")
}

// TestFullReloadKeepsUngroupedEgressInBothLayers 两级出口资源消费**同一份**快照
// （§3.3b-1 的结构要求）：未编组账号独占的代理出口在全量 reload 后必须仍留在
// 出口池里（不被按路由根口径误剪），并在同一批次里作为保留键交给传输资源表。
func TestFullReloadKeepsUngroupedEgressInBothLayers(t *testing.T) {
	pool := newFakeEgressPool()
	px := &domain.Proxy{ID: 7, Scheme: domain.ProxySchemeSOCKS5, Host: "10.9.9.9", Port: 1080,
		Username: "u", Password: "p", Enabled: true}
	tplCodex := tpl(1, domain.FormatOpenAIResponses, []string{"gpt-5"})
	tplCodex.CredentialType = credential.TypeCodexOAuth
	ungrouped := proxyAcc(t, 3, tplCodex, px)
	loader := &universeLoader{
		memLoader: newMemLoader(map[int64][]*domain.Account{}),
		ungrouped: []*domain.Account{ungrouped},
	}
	spec := proxySpec("socks5", "10.9.9.9", 1080, "u", "p")
	want := pool.For(spec)

	table := newRecordingResources()
	cfg := testCfg()
	cfg.Egress = pool
	cfg.ClientResources = table
	newSchedWithCfg(t, cfg, loader)

	require.Same(t, want, pool.For(spec), "未编组账号的出口 client 不得被按 byID 口径误剪")
	require.Equal(t, 1, pool.Size())
	keep, ok := table.retained(0, 3)
	require.True(t, ok)
	require.Equal(t, domain.EgressResourceKey(egressapi.ResourceKey(want)), keep[0],
		"同一批次交给传输资源表的是同一个出口的资源键")
}

// TestReconcileBatchesTakeSequenceInsidePublisherLock A/B 屏障：旧批次 A 在发布锁内
// 取号后、锁外 socket 收尾卡住；新批次 B 在同锁内取到更大的号并**先**完成应用；A
// 恢复后才轮到它的应用。代号必须仍按**锁内顺序**单调（[2,1]）——传输资源表用这个
// 号拒绝旧批次回退资源可见性。
func TestReconcileBatchesTakeSequenceInsidePublisherLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	var mu sync.Mutex
	var applied []uint64
	table := &applyRecorder{onApply: func(gen uint64) {
		mu.Lock()
		applied = append(applied, gen)
		mu.Unlock()
	}}
	s := &Scheduler{publisher: &routingPublisher{}, cfg: Config{
		RetireThread: func(int64, string) {
			close(entered)
			<-release
		},
		ClientResources: table,
	}}

	// 批次 A = 旧配置（账号 1）；线程退役把它卡在锁外。
	go func() {
		defer close(done)
		s.withPublisherLock(func(b *poolReclaim) {
			b.Threads = []identitypool.ThreadRetire{{AccountID: 1, ThreadKey: "old-thread"}}
			cfg, ferr := s.accounts.fullLocked(nil, []*domain.Account{{ID: 1}}, nil, s.clientAccounts())
			if ferr != nil {
				t.Errorf("fullLocked: %v", ferr) // 非测试 goroutine：不用 require（见上）
				return
			}
			b.config = &cfg
		})
	}()
	<-entered // A 已取号（1）并进入锁外收尾

	// 批次 B = 新配置（删 1、加 2）：在 A 的锁外收尾期间取号（2）并先应用。
	s.withPublisherLock(func(b *poolReclaim) {
		cfg, err := s.accounts.fullLocked(nil, []*domain.Account{{ID: 2}}, nil, s.clientAccounts())
		require.NoError(t, err)
		b.config = &cfg
	})

	close(release)
	<-done

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []uint64{2, 1}, applied, "应用顺序被交错（B 先），代号仍按锁内顺序单调")
	require.Equal(t, uint64(2), s.accounts.gen)
}

// applyRecorder 只记录批次代号的传输资源表替身。
type applyRecorder struct {
	onApply func(gen uint64)
}

func (r *applyRecorder) Accounts() []int64 { return nil }

func (r *applyRecorder) ApplyBatch(batch domain.ResourceBatch) domain.ResourceApplyStatus {
	if r.onApply != nil {
		r.onApply(batch.Gen)
	}
	return domain.ResourceInstalled
}
