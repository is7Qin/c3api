// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/egress"
)

func reentryBPS(t *testing.T, id int64) *domain.Account {
	t.Helper()
	tpl := probeTpl(9, credential.TypeBPS, domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS)
	tpl.Models = []string{"m"}
	a := probeAcc(id, tpl, 3, "")
	a.Enabled, a.MaxConcurrency, a.FailureEpoch, a.BPSAuthEpoch = true, 4, 5, 2
	profile, err := sdkbridge.NewBPSLogin(nil).GenerateProfile()
	require.NoError(t, err)
	enc := base64.RawURLEncoding.EncodeToString
	at := enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc([]byte(`{"chatgpt_account_id":"test","exp":4102444800}`)) + ".sig"
	a.Ext = &domain.AccountExt{AccountID: id, CredentialType: credential.TypeBPS, BPSProfile: profile,
		CodexOAuthToken: &at, CodexOAuthRefreshToken: new("test"), CodexAccountID: new("test"), BPSAuthEpoch: 2}
	return a
}

func reentryTables(t *testing.T) (*egress.Pool, clientResources, *sdkbridge.BPS) {
	t.Helper()
	var dials atomic.Int64
	t.Cleanup(func() { require.Zero(t, dials.Load(), "installation and Prepare must not dial") })
	pool := egress.NewPool(&http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, context.Canceled
	}}})
	codex := sdkbridge.NewClientTable()
	table := sdkbridge.NewBPSClientTable(pool)
	resources := clientResources{codex: codex, bps: table}
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	adapter := sdkbridge.NewBPSWithTable(rdb, table, nil)
	t.Cleanup(func() { require.NoError(t, adapter.Close()) })
	return pool, resources, adapter
}

func TestReentryApplyOrderIncompleteBatch(t *testing.T) {
	pool, resources, adapter := reentryTables(t)
	codex := resources.codex.(*sdkbridge.ClientTable)
	prepare := func(a *domain.Account, eg *egress.Client) error {
		cred := domain.CredentialFromExt(a.Ext)
		cred.IdentityRevision, cred.FailureEpoch = a.IdentityRevision, a.FailureEpoch
		p, err := adapter.Prepare(t.Context(), sdkbridge.BPSRequestSource{Credential: cred, Egress: eg, Format: domain.FormatOpenAIResponses})
		if err == nil {
			require.NoError(t, p.Close())
		}
		return err
	}
	old, next := reentryBPS(t, 1), reentryBPS(t, 2)
	first := domain.AccountResourceDirective{AccountID: old.ID, Action: domain.ResourceRetain, IdentityRevision: 3, FailureEpoch: 5, BPSAuthEpoch: 2,
		PrimaryOK: true, BPSClients: []*egress.Client{pool.Direct()}, Keep: []domain.RetainedEgress{{Since: 1}}}
	resources.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{first}})
	require.NoError(t, prepare(old, pool.Direct()))
	provider := sdkbridge.NewCodex(nil, pool, codex, sdkbridge.RotationDeps{})
	_, err := provider.Prepare(&domain.AccountCredential{AccountID: 7, PATKey: "test"})
	require.NoError(t, err)
	entry := codex.Get(7)
	require.NotNil(t, entry)

	primary := pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8001})
	backup := pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8002})
	second := first
	second.AccountID, second.Primary = next.ID, egress.ResourceKey(primary)
	second.BPSClients = []*egress.Client{primary, backup}
	second.Keep = []domain.RetainedEgress{{Key: second.Primary, Since: 2}, {Key: egress.ResourceKey(backup), Since: 2}, {Since: 2}}
	batch := domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{
		{AccountID: old.ID, Action: domain.ResourceDelete}, {AccountID: 7, Action: domain.ResourceDelete}, second,
	}}
	egress.CloseClients(pool.Detach(map[[16]byte]struct{}{second.Primary: {}}))
	status := resources.ApplyBatch(batch)
	require.NoError(t, prepare(old, pool.Direct()), "a missing backup must reject the whole batch, including earlier removals")
	require.ErrorIs(t, prepare(next, primary), sdkbridge.ErrBPSEgressRequired)
	require.Same(t, entry, codex.Get(7))
	require.Equal(t, domain.ResourceFailed, status)
	backup = pool.For(backup.Spec)
	require.Equal(t, domain.ResourceFailed, resources.ApplyBatch(batch), "same-spec replacement is not the declared object")
	batch.Directives[2].BPSClients = []*egress.Client{primary, backup}
	require.Equal(t, domain.ResourceInstalled, resources.ApplyBatch(batch))
	require.Nil(t, codex.Get(7))
	require.ErrorIs(t, prepare(old, pool.Direct()), sdkbridge.ErrBPSEgressRequired)
	require.NoError(t, prepare(next, primary))
	require.NoError(t, prepare(next, backup))
	require.ErrorIs(t, prepare(next, pool.Direct()), sdkbridge.ErrBPSEgressRequired)
	require.Equal(t, domain.ResourceSuperseded, resources.ApplyBatch(batch))
	require.Equal(t, domain.ResourceInstalled, codex.ApplyBatch(domain.ResourceBatch{Gen: 4}))
	require.Equal(t, domain.ResourceSuperseded, resources.ApplyBatch(domain.ResourceBatch{Gen: 3}), "BPS success alone is insufficient")
	require.NoError(t, adapter.Close())
	batch.Gen = 5
	require.Equal(t, domain.ResourceClosed, resources.ApplyBatch(batch))
	require.ErrorIs(t, prepare(next, primary), sdkbridge.ErrBPSEgressRequired)
	require.Equal(t, domain.ResourceInstalled, codex.ApplyBatch(domain.ResourceBatch{Gen: 5}), "closed BPS must not consume Codex generation")
}

type reentryLoader struct {
	readyLoader
	current, peer *domain.Account
	full, groups  atomic.Int32
}

func (l *reentryLoader) LoadGroupsAccountsFull(ctx context.Context) (map[int64][]*domain.Account, []*domain.Account, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	l.full.Add(1)
	return map[int64][]*domain.Account{10: {l.current}, 20: {l.peer}}, []*domain.Account{l.current, l.peer}, nil
}

func (l *reentryLoader) LoadGroupAccounts(_ context.Context, id int64) ([]*domain.Account, error) {
	l.groups.Add(1)
	return map[int64][]*domain.Account{10: {l.current}, 20: {l.peer}}[id], nil
}

func reentryProxies(t *testing.T, a *domain.Account) {
	t.Helper()
	require.NoError(t, a.SetProxyIDs([]int64{8, 9}))
	a.Proxy = &domain.Proxy{ID: 8, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 8001, Enabled: true}
	a.AdditionalProxies = []*domain.Proxy{{ID: 9, Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 8002, Enabled: true}}
}

func TestReentryApplyOrderRebuiltBackup(t *testing.T) {
	pool, resources, adapter := reentryTables(t)
	a := reentryBPS(t, 1)
	reentryProxies(t, a)
	l := &reentryLoader{current: a, peer: reentryBPS(t, 2)}
	s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: pool, ClientResources: resources},
		l, rule.New(rule.Config{}, readyRuleStore{}, nil, nil, nil), nil, nil, nil, nil)
	require.NoError(t, s.InvalidateAllSync())
	primary := pool.For(a.Proxy.EgressSpec())
	backup := pool.For(a.AdditionalProxies[0].EgressSpec())
	egress.CloseClients(pool.Detach(map[[16]byte]struct{}{egress.ResourceKey(primary): {}}))
	require.NoError(t, s.InvalidateAllSync())
	rebuilt, ok := pool.Lookup(egress.ResourceKey(backup))
	require.True(t, ok)
	require.NotSame(t, backup, rebuilt)
	cred := domain.CredentialFromExt(a.Ext)
	cred.IdentityRevision, cred.FailureEpoch = a.IdentityRevision, a.FailureEpoch
	p, err := adapter.Prepare(t.Context(), sdkbridge.BPSRequestSource{Credential: cred, Egress: rebuilt, Format: domain.FormatOpenAIResponsesWS})
	require.NoError(t, err, "equal static digests cannot resurrect the old backup pointer on retry")
	require.NoError(t, p.Close())
}

type reentryApplyGate struct {
	clientResources
	ctx                                 context.Context
	hold                                uint64
	staged, install, installed, receipt chan struct{}
	status                              domain.ResourceApplyStatus // read after installed
	applied                             atomic.Uint64
}

func newReentryApplyGate(ctx context.Context, resources clientResources, hold uint64) *reentryApplyGate {
	return &reentryApplyGate{clientResources: resources, ctx: ctx, hold: hold,
		staged: make(chan struct{}), install: make(chan struct{}), installed: make(chan struct{}), receipt: make(chan struct{})}
}

func (g *reentryApplyGate) ApplyBatch(b domain.ResourceBatch) domain.ResourceApplyStatus {
	if b.Gen == g.hold {
		close(g.staged)
		select {
		case <-g.install:
		case <-g.ctx.Done():
		}
	}
	status := g.clientResources.ApplyBatch(b)
	if status == domain.ResourceInstalled {
		g.applied.Store(b.Gen)
	}
	if b.Gen == g.hold {
		g.status = status
		close(g.installed)
		select {
		case <-g.receipt:
		case <-g.ctx.Done():
		}
	}
	return status
}

func (g *reentryApplyGate) wait(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-g.ctx.Done():
		t.Fatal("timed out during resource handoff")
	}
}

func reentryPreparer(t *testing.T, ctx context.Context, s *scheduler.Scheduler, adapter *sdkbridge.BPS) func(int64, int64, domain.RequestFormat, uint64) *egress.Client {
	return func(group, want int64, format domain.RequestFormat, gen uint64) *egress.Client {
		t.Helper()
		sel, err := s.Select(group, format, "m")
		require.NoError(t, err)
		defer sel.Handle.Release()
		require.Equal(t, want, sel.AccountID)
		cred := sel.HandleOrDetached().Credential()
		require.Equal(t, gen, cred.ResourceGeneration)
		p, err := adapter.Prepare(ctx, sdkbridge.BPSRequestSource{Credential: cred, Format: format, Egress: sel.Egress})
		require.NoError(t, err)
		require.Same(t, sel.Egress, p.Egress())
		require.NoError(t, p.Close())
		return sel.Egress
	}
}

func TestReentryApplyOrder(t *testing.T) {
	pool, resources, adapter := reentryTables(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate := newReentryApplyGate(ctx, resources, 2)
	l := &reentryLoader{current: reentryBPS(t, 1), peer: reentryBPS(t, 2)}
	l.current.Ext.BindingID = 51
	s := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: pool, ClientResources: gate},
		l, rule.New(rule.Config{}, readyRuleStore{}, nil, nil, nil), nil, nil, nil, nil)
	require.NoError(t, s.InvalidateAllSync())
	compiling, publish := make(chan struct{}), make(chan struct{})
	fires := 0
	require.NoError(t, s.Start(ctx, &scheduler.CompilerSources{Prices: func() map[string]domain.ResolvedPrices {
		fires++ // serial compile lane
		if fires == 2 {
			close(compiling)
			select {
			case <-publish:
			case <-ctx.Done():
			}
		}
		return nil
	}}))
	t.Cleanup(func() {
		deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, s.Close(deadline))
		require.NoError(t, deadline.Err())
	})
	s.RequestCompile()
	waitFlush(t, func() bool { return s.View().DecisionView() != nil })
	prior := s.View()
	prepareSelected := reentryPreparer(t, ctx, s, adapter)
	prepareSelected(10, 1, domain.FormatOpenAIResponses, 1)
	prepareSelected(20, 2, domain.FormatOpenAIResponses, 1)
	next := reentryBPS(t, 3)
	next.Ext.BindingID = 51
	reentryProxies(t, next)
	l.current = next
	done := make(chan struct{})
	var loadErr error
	go func() {
		defer close(done)
		loadErr = s.InvalidateAllSync()
	}()
	checkGap := func() {
		t.Helper()
		require.Same(t, prior, s.View())
		sel, err := s.Select(10, domain.FormatOpenAIResponses, "m")
		require.Nil(t, sel)
		require.Error(t, err, "no old or new dispatch during the handoff")
		prepareSelected(20, 2, domain.FormatOpenAIResponses, 1)
	}
	gate.wait(t, gate.staged)
	checkGap()
	close(gate.install)
	gate.wait(t, gate.installed)
	checkGap()
	close(gate.receipt)
	gate.wait(t, done)
	require.NoError(t, loadErr)
	gate.wait(t, compiling)
	checkGap()
	close(publish)
	waitFlush(t, func() bool { return s.View() != prior })
	for i, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		eg := prepareSelected(10, 3, format, 2)
		require.Equal(t, 8001+i, eg.Spec.Port)
	}
	prepareSelected(20, 2, domain.FormatOpenAIResponses, 2)
}

// Only the sync worker gets this marker. Full and group loads sample the same
// unchanged revision without waiting (their probe runs under publisher.mu).
type reentrySyncProbe struct{ entered, resume chan struct{} }

func (p *reentrySyncProbe) CompileStalenessSnapshot(ctx context.Context) (domain.CompileStaleness, error) {
	if ctx.Value(p) == true {
		select {
		case p.entered <- struct{}{}:
		case <-ctx.Done():
		}
		select {
		case <-p.resume:
		case <-ctx.Done():
		}
	}
	return domain.CompileStaleness{}, nil
}

type reentryBackstop struct {
	*scheduler.Scheduler
	gate            *reentryApplyGate
	probe           *reentrySyncProbe
	pool            *egress.Pool
	prepareSelected func(int64, int64, domain.RequestFormat, uint64) *egress.Client
}

func startReentryBackstop(t *testing.T, l *reentryLoader, hold uint64) reentryBackstop {
	t.Helper()
	pool, resources, adapter := reentryTables(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	gate := newReentryApplyGate(ctx, resources, hold)
	probe := &reentrySyncProbe{make(chan struct{}), make(chan struct{})}
	s := scheduler.New(scheduler.Config{SyncInterval: time.Millisecond, Egress: pool, ClientResources: gate, StalenessProbe: probe},
		l, rule.New(rule.Config{}, readyRuleStore{}, nil, nil, nil), nil, nil, nil, nil)
	t.Cleanup(func() {
		cancel()
		deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, s.Close(deadline))
		require.NoError(t, deadline.Err())
	})
	require.NoError(t, s.InvalidateAllSync())
	require.NoError(t, s.Start(context.WithValue(ctx, probe, true), &scheduler.CompilerSources{}))
	gate.wait(t, probe.entered)
	s.RequestCompile()
	waitFlush(t, func() bool { return s.View().DecisionView() != nil })
	return reentryBackstop{s, gate, probe, pool, reentryPreparer(t, ctx, s, adapter)}
}

func (b reentryBackstop) tick(t *testing.T) {
	t.Helper()
	select {
	case b.probe.resume <- struct{}{}:
	case <-b.gate.ctx.Done():
		t.Fatal("backstop did not resume")
	}
	// Entering the next probe proves the previous tick (including its receipt) finished.
	b.gate.wait(t, b.probe.entered)
}

func TestReentryApplyOrderQuietReissue(t *testing.T) {
	codex := &rotationLoader{store: newCodexRotationStore("test-at", "test-rt")}
	l := &reentryLoader{current: reentryBPS(t, 1), peer: codex.accounts()[0]}
	b := startReentryBackstop(t, l, 3)
	late, err := b.Select(20, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer late.Handle.Release()
	initial := b.View()
	l.peer = reentryBPS(t, 2)
	require.NoError(t, b.InvalidateAllSync()) // remove the Codex account before its first Prepare
	waitFlush(t, func() bool { return b.View() != initial })
	prior := b.View()
	next := *l.current
	reentryProxies(t, &next)
	l.current = &next
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.InvalidateGroup(10)
	}()
	g := b.gate
	g.wait(t, g.staged)
	require.Equal(t, int32(1), l.groups.Load())
	require.Same(t, prior, b.View())

	// The incremental batch has already sampled Accounts(). Only a later
	// reissue can discover and delete this real late-created entry.
	table := g.codex.(*sdkbridge.ClientTable)
	cred := late.HandleOrDetached().Credential()
	_, err = sdkbridge.NewCodex(nil, b.pool, table, sdkbridge.RotationDeps{}).Prepare(&cred)
	require.NoError(t, err)
	require.NotNil(t, table.Get(late.AccountID))
	b.tick(t)
	require.Nil(t, table.Get(late.AccountID))
	require.Equal(t, uint64(4), g.applied.Load())
	require.Equal(t, int32(2), l.full.Load(), "quiet reissue must not reload")
	waitFlush(t, func() bool { return b.View() != prior })
	paired := b.View() // already published without the lower receipt

	close(g.install)
	close(g.receipt)
	g.wait(t, done)
	require.Equal(t, domain.ResourceSuperseded, g.status)
	require.Equal(t, uint64(4), g.applied.Load())
	require.Same(t, paired, b.View())
	require.Equal(t, 8001, b.prepareSelected(10, 1, domain.FormatOpenAIResponses, 3).Spec.Port)
	require.Equal(t, 8002, b.prepareSelected(10, 1, domain.FormatOpenAIResponsesWS, 3).Spec.Port)
}

func TestReentryApplyOrderBackstopRetry(t *testing.T) {
	l := &reentryLoader{current: reentryBPS(t, 1), peer: reentryBPS(t, 2)}
	l.current.Ext.BindingID = 51
	b := startReentryBackstop(t, l, 2)
	g := b.gate
	prior := b.View()
	b.prepareSelected(10, 1, domain.FormatOpenAIResponses, 1)
	next := reentryBPS(t, 3)
	next.Ext.BindingID = 51
	reentryProxies(t, next)
	l.current = next
	done := make(chan struct{})
	var loadErr error
	go func() {
		defer close(done)
		loadErr = b.InvalidateAllSync()
	}()
	g.wait(t, g.staged)
	primary, ok := b.pool.Lookup(next.Proxy.EgressSpec().Key())
	require.True(t, ok)
	key := next.AdditionalProxies[0].EgressSpec().Key()
	backup, ok := b.pool.Lookup(key)
	require.True(t, ok)
	egress.CloseClients(b.pool.Detach(map[[16]byte]struct{}{egress.ResourceKey(primary): {}}))
	require.True(t, backup.Detached())
	close(g.install)
	close(g.receipt)
	g.wait(t, done)
	require.NoError(t, loadErr)
	require.Equal(t, domain.ResourceFailed, g.status)
	require.Same(t, prior, b.View())
	sel, err := b.Select(10, domain.FormatOpenAIResponses, "m")
	require.Nil(t, sel)
	require.Error(t, err, "failure must not reopen the revoked account or publish its replacement")
	b.prepareSelected(20, 2, domain.FormatOpenAIResponses, 1)

	b.tick(t) // unchanged probe: only the failed receipt can force a full retry
	require.Equal(t, int32(3), l.full.Load())
	require.Equal(t, uint64(3), g.applied.Load())
	rebuilt, ok := b.pool.Lookup(key)
	require.True(t, ok)
	require.NotSame(t, backup, rebuilt)
	waitFlush(t, func() bool { return b.View() != prior })
	require.Same(t, primary, b.prepareSelected(10, 3, domain.FormatOpenAIResponses, 3))
	require.Same(t, rebuilt, b.prepareSelected(10, 3, domain.FormatOpenAIResponsesWS, 3))
}
