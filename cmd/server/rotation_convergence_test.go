// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// spec credential-rotation-propagation §N1 / V4 / V8（落点：组合根，邻 dispatcher_test.go）：
//
//   - V4 接收端**不新增代码路径**：轮转广播复用既有的 `Change{Groups}` →
//     `Accounts(gids,false)` → `Debouncer` → `InvalidateTargets` 组重载；
//   - V8 两实例收敛：A 轮转（SDK 刷新 → CAS 回写 → 组广播）之后，B 所在实例收到
//     组变更 → 组重载读到新凭据 → 下一个请求用**新 AT** 出网，且 B 一次 refresh 都
//     没发生。
//
// V8 的失败面必须在同一用例里被观测到，否则"广播有作用"只是断言了日志：B 拿旧快照
// 请求时上游回 403（旧 AT 已作废），SDK 不会因为 403 自愈——它只会把陈旧凭据继续
// 送出去。这正是生产 2026-12-17 的长尾。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/invalidate"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/egress"
)

// rotationCodexGroup 本用例的唯一组：广播载荷就是它。
const rotationCodexGroup int64 = 20

// codexRotationStore 共享的持久化替身：**带 CAS 语义**的轮转写面 + 凭据读面。
//
// CAS 与生产仓储逐条对齐（spec §N3）：K 不等 ⇒ ErrStaleIdentityRevision；
// 旧 AT 不等 ⇒ ErrStaleCredential；命中才写。两个实例看到的是同一份"DB"。
type codexRotationStore struct {
	mu           sync.Mutex
	accountID    int64
	identityRev  int64
	failureEpoch int64
	at, rt       string
	expires      *time.Time
	writes       int
	lookups      atomic.Int32
}

func newCodexRotationStore(at, rt string) *codexRotationStore {
	return &codexRotationStore{
		accountID: 7, identityRev: 1, failureEpoch: 1, at: at, rt: rt,
		expires: new(time.Now().Add(time.Hour)),
	}
}

func (s *codexRotationStore) WriteOAuthRotationCAS(ctx context.Context, w domain.RotationWrite) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes++
	if w.AccountID != s.accountID || w.ExpectedIdentityRevision != s.identityRev {
		return fmt.Errorf("%w: account_id=%d", storeerr.ErrStaleIdentityRevision, w.AccountID)
	}
	if w.ExpectedAccessToken != s.at {
		return fmt.Errorf("%w: account_id=%d", storeerr.ErrStaleCredential, w.AccountID)
	}
	s.at, s.rt = w.AccessToken, w.RefreshToken
	if w.ExpiresAt != nil {
		s.expires = w.ExpiresAt
	}
	return nil
}

// credential 每次重载读取同一行的内容 + (K,E)；摘要与代际由实际的选号视图提供。
func (s *codexRotationStore) credential() *domain.AccountCredential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &domain.AccountCredential{
		AccountID: s.accountID, CredentialType: credential.TypeCodexOAuth,
		OAuthToken: s.at, OAuthRefreshToken: s.rt, OAuthExpiresAt: s.expires,
		IdentityRevision: s.identityRev, FailureEpoch: s.failureEpoch,
	}
}

func (s *codexRotationStore) writesN() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func (s *codexRotationStore) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	s.lookups.Add(1)
	if accountID != s.accountID {
		return nil, nil
	}
	return []int64{rotationCodexGroup}, ctx.Err()
}

// codexRotationPublisher 记录 `schedGroupPub.PublishGroups` 发出的组集（NOTIFY 载荷）。
type codexRotationPublisher struct {
	mu    sync.Mutex
	calls [][]int64
}

func (p *codexRotationPublisher) PublishGroups(ctx context.Context, gids []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, append([]int64(nil), gids...))
}

func (p *codexRotationPublisher) snapshot() [][]int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]int64, len(p.calls))
	copy(out, p.calls)
	return out
}

// codexRotationUpstream 上游替身：旧 AT 未轮转前 401（触发 SDK 单飞刷新），轮转后
// 403（旧 AT 已作废；**只有 401 才会自愈**）；新 AT 恒 200。
type codexRotationUpstream struct {
	rotated atomic.Bool
	mu      sync.Mutex
	auths   []string
	url     string
}

func newCodexRotationUpstream(t *testing.T) *codexRotationUpstream {
	t.Helper()
	u := &codexRotationUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		u.mu.Lock()
		u.auths = append(u.auths, auth)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case auth == "Bearer at-new":
			_, _ = w.Write([]byte(`{"created":1720000000,"data":[{"b64_json":"QUJD"}]}`))
		case !u.rotated.Load():
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"token_expired"}}`))
		default:
			// 旧 AT 已被轮转作废：上游回 403——SDK 不会因此刷新（这正是缺口）。
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden"}}`))
		}
	}))
	u.url = srv.URL
	t.Cleanup(srv.Close)
	return u
}

func (u *codexRotationUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.auths...)
}

func (u *codexRotationUpstream) lastAuth() string {
	seen := u.seen()
	if len(seen) == 0 {
		return ""
	}
	return seen[len(seen)-1]
}

// rotationRewriteTransport 把官方端点重写到本地桩（与 sdkbridge/proxy 测试同款形态：
// 保留 path，只换 scheme/host）。
type rotationRewriteTransport struct{ target *url.URL }

func (rt rotationRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// A 的组装载阻塞在真实 scheduler 发布锁内；B 的装载不阻塞。两边都从同一行重读。
type rotationLoader struct {
	store            *codexRotationStore
	started, release chan struct{}
	full, loads      atomic.Int32
}

func (l *rotationLoader) accounts() []*domain.Account {
	c := l.store.credential()
	return []*domain.Account{{
		ID: c.AccountID, Enabled: true, TemplateID: 1, MaxConcurrency: 2,
		LifecycleRevision: 1, IdentityRevision: c.IdentityRevision, FailureEpoch: c.FailureEpoch,
		Template: &domain.Template{ID: 1, CredentialType: c.CredentialType,
			SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"m"}},
		Ext: &domain.AccountExt{AccountID: c.AccountID, CredentialType: c.CredentialType,
			CodexIdentity: &domain.CodexIdentity{InstallationID: "inst"}, CodexAccountID: new("test"),
			CodexOAuthToken: &c.OAuthToken, CodexOAuthRefreshToken: &c.OAuthRefreshToken, CodexOAuthExpiresAt: c.OAuthExpiresAt},
	}}
}

func (l *rotationLoader) LoadGroupsAccounts(context.Context) (map[int64][]*domain.Account, error) {
	l.full.Add(1)
	return map[int64][]*domain.Account{rotationCodexGroup: l.accounts()}, nil
}

func (l *rotationLoader) LoadGroupAccounts(ctx context.Context, id int64) ([]*domain.Account, error) {
	first := l.loads.Add(1) == 1
	if id != rotationCodexGroup {
		return nil, fmt.Errorf("unexpected group %d", id)
	}
	if first && l.started != nil {
		close(l.started)
		select {
		case <-l.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return l.accounts(), nil
}

func newRotationCodexInstance(t *testing.T, l *rotationLoader, publisher *codexRotationPublisher, pool *egress.Pool) (*sdkbridge.Codex, *scheduler.Scheduler, *invalidate.Debouncer) {
	t.Helper()
	re := rule.New(rule.Config{}, readyRuleStore{}, nil, nil, nil)
	clients := sdkbridge.NewClientTable()
	sched := scheduler.New(scheduler.Config{
		SyncInterval: time.Hour, Egress: pool, ClientResources: clients, RetireThread: clients.RetireThread,
	}, l, re, nil, nil, nil, nil)
	require.NoError(t, sched.Start(t.Context(), &scheduler.CompilerSources{}))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		require.NoError(t, sched.Close(ctx))
	})
	require.NoError(t, sched.InvalidateAllSync())
	inv := invalidate.New(invalidate.Config{Window: time.Millisecond, Sched: sched, Clients: &recClients2{}, Auth: &recAuth2{}})
	require.NoError(t, inv.Start(t.Context()))
	a := sdkbridge.NewCodex(nil, pool, clients, sdkbridge.RotationDeps{
		Store: l.store, InvalidateSnapshot: inv.Rotation, GroupSource: l.store, Publisher: publisher,
		ReadPersistedCredential: func(context.Context, int64) (*domain.AccountCredential, error) {
			return l.store.credential(), nil
		},
	})
	return a, sched, inv
}

func rotationSnapshot(t *testing.T, sched *scheduler.Scheduler, want string) *domain.AccountCredential {
	t.Helper()
	waitFlush(t, func() bool {
		a, ok := sched.ProbeAccount(7)
		return ok && sched.View().DecisionView() != nil && *a.Ext.CodexOAuthToken == want
	})
	sel, err := sched.Select(rotationCodexGroup, domain.FormatOpenAIResponses, "m")
	require.NoError(t, err)
	defer sel.Handle.Release()
	c := sel.Handle.Credential()
	require.True(t, c.OAuthToken == want, "published lease must carry the expected credential")
	return &c
}

// TestTwoCodexInstancesConvergeAfterRotation V8：A 轮转 → 组广播 → B 组重载 → B 用
// 新 AT 成功，且 B 全程零 refresh。
func TestTwoCodexInstancesConvergeAfterRotation(t *testing.T) {
	store := newCodexRotationStore("at-old", "rt-same")
	publisher := &codexRotationPublisher{}
	upstream := newCodexRotationUpstream(t)

	// SDK 的刷新端点固定走官方 URL，测试用环境变量覆盖（与 sdkbridge 用例同款）。
	var refreshCalls atomic.Int64
	refreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		upstream.rotated.Store(true)
		w.Header().Set("Content-Type", "application/json")
		// **RT 不变**：只换 AT。这条正是 §N2 的缺口形态——只看 RT 的旧实现会复用条目。
		_, _ = w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-same"}`))
	}))
	t.Cleanup(refreshSrv.Close)
	t.Setenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE", refreshSrv.URL)

	target, err := url.Parse(upstream.url)
	require.NoError(t, err)
	egPool := egress.NewPool(&http.Client{Transport: rotationRewriteTransport{target: target}})

	local := &rotationLoader{store: store, started: make(chan struct{}), release: make(chan struct{})}
	remote := &rotationLoader{store: store}
	a, schedA, _ := newRotationCodexInstance(t, local, publisher, egPool)
	b, schedB, invB := newRotationCodexInstance(t, remote, publisher, egPool)
	d := &dispatcher{inv: invB, svc: &recSettings2{}}
	staleCred := rotationSnapshot(t, schedB, "at-old")
	credA := rotationSnapshot(t, schedA, "at-old")

	// A 轮转时把本地组加载卡在发布锁内。SDK 必须能完成刷新和请求重试，组广播也不等锁。
	ctx := t.Context()
	unblock := sync.OnceFunc(func() { close(local.release) })
	done := make(chan struct{})
	t.Cleanup(func() {
		unblock()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("request did not exit after releasing the loader")
		}
	})
	var img *domain.ImageResponse
	var errA error
	go func() {
		defer close(done)
		img, errA = a.GenerateImage(ctx, credA, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	}()
	select {
	case <-local.started:
	case <-time.After(4 * time.Second):
		t.Fatal("local group reload did not start")
	}
	select {
	case <-done:
		require.NoError(t, errA, "A 的 401 会自愈：SDK 单飞刷新后重试")
		require.NotNil(t, img)
		require.Len(t, img.Data, 1)
	case <-time.After(4 * time.Second):
		t.Fatalf("SDK waiting for local reload: writes=%d lookups=%d broadcasts=%d", store.writesN(), store.lookups.Load(), len(publisher.snapshot()))
	}
	require.EqualValues(t, 1, store.lookups.Load())
	require.Equal(t, int64(1), refreshCalls.Load(), "A 恰一次 refresh")
	require.Equal(t, 1, store.writesN(), "回写走 CAS 且成功")
	require.True(t, store.credential().OAuthToken == "at-new", "DB 已被 A 写成新 AT")
	require.Equal(t, [][]int64{{rotationCodexGroup}}, publisher.snapshot(),
		"轮转成功后必须广播受影响组（§N1：走既有 Change{Groups} 链）")

	// —— 缺口面：B 仍持旧快照 ⇒ 上游 403，SDK **不**刷新 ——
	_, err = b.GenerateImage(context.Background(), staleCred, b.DirectEgress(),
		&domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err, "旧 AT 已作废：403 不会自愈")
	require.Equal(t, int64(1), refreshCalls.Load(), "403 **不触发** refresh（缺口：靠刷新自愈不成立）")
	require.True(t, upstream.lastAuth() == "Bearer at-old", "组重载前 B 出网仍用旧 AT")

	// —— 接收端：既有 Dispatcher 消费 Change{Groups}（无新字段/接口）→ 组重载 ——
	d.Apply(context.Background(), notify.Change{Groups: publisher.snapshot()[0]})
	snap := rotationSnapshot(t, schedB, "at-new")
	require.True(t, staleCred.CredentialDigest != snap.CredentialDigest, "同 RT、只换 AT：摘要必须变")
	unblock()
	rotationSnapshot(t, schedA, "at-new")
	for _, l := range []*rotationLoader{local, remote} {
		require.EqualValues(t, 1, l.full.Load(), "只有初始装载是全量")
		require.EqualValues(t, 1, l.loads.Load(), "按受影响组定向重载一次")
	}

	// —— 收敛：B 用重载后的凭据请求 → 新 AT 200，且全程零 refresh ——
	imgB, err := b.GenerateImage(context.Background(), snap, b.DirectEgress(),
		&domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err, "组重载后 B 必须用新 AT 成功")
	require.Len(t, imgB.Data, 1)
	require.True(t, upstream.lastAuth() == "Bearer at-new", "B 出网用的是 DB 新 AT")
	require.Equal(t, int64(1), refreshCalls.Load(), "B 全程未发生 refresh（收敛靠传播，不靠自愈）")
	require.Equal(t, 1, store.writesN(), "B 不产生新的轮转写（它只是采纳 DB 真值）")
}

// TestDispatcherAppliesRotationGroups V4：`Change{Groups}` 走既有
// `Accounts(gids,false)` → 一次 `InvalidateTargets` 组重载；`notify.Change` 上没有
// 任何"按账号"的新字段（轮转复用组级链，不新增传播机制）。
func TestDispatcherAppliesRotationGroups(t *testing.T) {
	fields := make([]string, 0, 16)
	typ := reflect.TypeFor[notify.Change]()
	for i := range typ.NumField() {
		fields = append(fields, typ.Field(i).Name)
	}
	require.NotContains(t, fields, "Accounts", "轮转不得新增按账号的 notify 字段（复用 Groups）")
	require.NotContains(t, fields, "AccountIDs", "轮转不得新增按账号的 notify 字段（复用 Groups）")
	require.Contains(t, fields, "Groups")

	rig := newTestDispatcher(t)
	rig.d.Apply(context.Background(), notify.Change{Groups: []int64{rotationCodexGroup}})
	waitFlush(t, func() bool {
		_, g := rig.sched.counts()
		return len(g) > 0
	})
	full, gids := rig.sched.counts()
	require.Zero(t, full, "组级定向重载：不得退化成全量")
	require.Equal(t, []int64{rotationCodexGroup}, gids, "一次 InvalidateTargets 带上广播组")
	require.Equal(t, 0, rig.clients.calls(), "轮转不是模板/upstream_key 变更，不碰 client 工厂")
	rig.sched.mu.Lock()
	defer rig.sched.mu.Unlock()
	require.Empty(t, rig.sched.accounts, "远端组变更不得派生本地账号标记")
}
