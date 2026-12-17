// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// spec credential-rotation-propagation §N1 / V4 / V8（落点：组合根，邻 dispatcher_test.go）：
//
//   - V4 接收端**不新增代码路径**：轮转广播复用既有的 `Change{Groups}` →
//     `Accounts(gids,false)` → `Debouncer` → `InvalidateGroups` 组重载；
//   - V8 两实例收敛：A 轮转（SDK 刷新 → CAS 回写 → 组广播）之后，B 所在实例收到
//     组变更 → 组重载读到新凭据 → 下一个请求用**新 AT** 出网，且 B 一次 refresh 都
//     没发生。
//
// V8 的失败面必须在同一用例里被观测到，否则"广播有作用"只是断言了日志：B 拿旧快照
// 请求时上游回 403（旧 AT 已作废），SDK 不会因为 403 自愈——它只会把陈旧凭据继续
// 送出去。这正是生产 2026-12-17 的长尾。

import (
	"context"
	"crypto/sha256"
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

// credential 模拟"一次快照重载读回的凭据"：内容 + (K,E) 同一次读，摘要按调度器的
// 口径由 (AT, RT) 派生（真实实现是 sha256(AT,RT,expires) 的 TLV 前像；这里只需要
// "同材料 ⇔ 同摘要"的等价关系）。
func (s *codexRotationStore) credential() *domain.AccountCredential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &domain.AccountCredential{
		AccountID: s.accountID, CredentialType: credential.TypeCodexOAuth,
		OAuthToken: s.at, OAuthRefreshToken: s.rt, OAuthExpiresAt: s.expires,
		IdentityRevision: s.identityRev, FailureEpoch: s.failureEpoch,
		CredentialDigest: codexDigestOf(s.at, s.rt),
	}
}

func (s *codexRotationStore) writesN() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

// codexDigestOf 测试侧的载荷摘要（同材料 ⇔ 同摘要；不同材料几乎必然不同）。
func codexDigestOf(at, rt string) [32]byte {
	return sha256.Sum256([]byte(at + "|" + rt))
}

// codexRotationGroups 轮转广播的组解析替身。
type codexRotationGroups struct {
	mu   sync.Mutex
	gids []int64
	err  error
}

func (g *codexRotationGroups) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	return append([]int64(nil), g.gids...), nil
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

// newRotationCodexInstance 造一个"实例"（独立 ClientTable/Auth 缓存 + 共享出口池）。
func newRotationCodexInstance(t *testing.T, store *codexRotationStore, groups *codexRotationGroups, publisher *codexRotationPublisher, egPool *egress.Pool) *sdkbridge.Codex {
	t.Helper()
	return sdkbridge.NewCodex(nil, egPool, sdkbridge.NewClientTable(), sdkbridge.RotationDeps{
		Store:              store,
		InvalidateSnapshot: func(int64) {},
		GroupSource:        groups,
		Publisher:          publisher,
		ReadPersistedCredential: func(ctx context.Context, accountID int64) (*domain.AccountCredential, error) {
			return store.credential(), nil
		},
	})
}

// rotationReloader 组重载目标替身：`InvalidateGroups` 是**接收端**的落点，hook 在
// 那里执行"快照重载"（读共享 store 的当前凭据），与生产的 loader 同构。
type rotationReloader struct {
	mu       sync.Mutex
	groups   []int64
	full     int
	onGroups func([]int64)
}

func (r *rotationReloader) InvalidateAll() {
	r.mu.Lock()
	r.full++
	r.mu.Unlock()
}

func (r *rotationReloader) InvalidateGroup(g int64) { r.InvalidateGroups([]int64{g}) }

func (r *rotationReloader) InvalidateGroups(ids []int64) {
	r.mu.Lock()
	r.groups = append(r.groups, ids...)
	hook := r.onGroups
	r.mu.Unlock()
	if hook != nil {
		hook(ids)
	}
}

func (r *rotationReloader) counts() (int, []int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.full, append([]int64(nil), r.groups...)
}

// TestTwoCodexInstancesConvergeAfterRotation V8：A 轮转 → 组广播 → B 组重载 → B 用
// 新 AT 成功，且 B 全程零 refresh。
func TestTwoCodexInstancesConvergeAfterRotation(t *testing.T) {
	store := newCodexRotationStore("at-old", "rt-same")
	groups := &codexRotationGroups{gids: []int64{rotationCodexGroup}}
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

	a := newRotationCodexInstance(t, store, groups, publisher, egPool)
	b := newRotationCodexInstance(t, store, groups, publisher, egPool)

	// B 所在实例的接收链：真实 dispatcher + 真实 Debouncer + 组重载 hook。
	var reloadMu sync.Mutex
	var bSnapshot *domain.AccountCredential
	reloader := &rotationReloader{onGroups: func([]int64) {
		cred := store.credential()
		reloadMu.Lock()
		bSnapshot = cred
		reloadMu.Unlock()
	}}
	inv := invalidate.New(invalidate.Config{
		Window:  time.Millisecond,
		Sched:   reloader,
		Clients: &recClients2{},
		Auth:    &recAuth2{},
	})
	d := &dispatcher{inv: inv, svc: &recSettings2{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, inv.Start(ctx))

	// —— B 的旧快照（组重载之前一直持这一版）——
	staleCred := store.credential()
	require.Equal(t, "at-old", staleCred.OAuthToken)

	// —— A 轮转：401 → SDK 单飞刷新 → CAS 回写 → 本地失效 + 组广播 ——
	credA := store.credential()
	img, err := a.GenerateImage(context.Background(), credA, a.DirectEgress(),
		&domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err, "A 的 401 会自愈：SDK 单飞刷新后重试")
	require.Len(t, img.Data, 1)
	require.Equal(t, int64(1), refreshCalls.Load(), "A 恰一次 refresh")
	require.Equal(t, 1, store.writesN(), "回写走 CAS 且成功")
	require.Equal(t, "at-new", store.credential().OAuthToken, "DB 已被 A 写成新 AT")
	require.Equal(t, [][]int64{{rotationCodexGroup}}, publisher.snapshot(),
		"轮转成功后必须广播受影响组（§N1：走既有 Change{Groups} 链）")

	// —— 缺口面：B 仍持旧快照 ⇒ 上游 403，SDK **不**刷新 ——
	_, err = b.GenerateImage(context.Background(), staleCred, b.DirectEgress(),
		&domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err, "旧 AT 已作废：403 不会自愈")
	require.Equal(t, int64(1), refreshCalls.Load(), "403 **不触发** refresh（缺口：靠刷新自愈不成立）")
	require.Equal(t, "Bearer at-old", upstream.lastAuth())

	// —— 接收端：既有 Dispatcher 消费 Change{Groups}（无新字段/接口）→ 组重载 ——
	d.Apply(context.Background(), notify.Change{Groups: publisher.snapshot()[0]})
	waitFlush(t, func() bool {
		_, g := reloader.counts()
		return len(g) > 0
	})
	full, gids := reloader.counts()
	require.Zero(t, full, "组级定向重载：不得退化成全量")
	require.Equal(t, []int64{rotationCodexGroup}, gids, "接收端按广播组定向重载")

	reloadMu.Lock()
	snap := bSnapshot
	reloadMu.Unlock()
	require.NotNil(t, snap, "组重载必须真的重读快照")
	require.Equal(t, "at-new", snap.OAuthToken, "重载后 B 的凭据是新 AT")
	require.NotEqual(t, staleCred.CredentialDigest, snap.CredentialDigest,
		"同 RT、只换 AT：摘要必须变（否则 B 的条目会被复用、旧 Auth 继续用旧 AT 出网）")

	// —— 收敛：B 用重载后的凭据请求 → 新 AT 200，且全程零 refresh ——
	imgB, err := b.GenerateImage(context.Background(), snap, b.DirectEgress(),
		&domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err, "组重载后 B 必须用新 AT 成功")
	require.Len(t, imgB.Data, 1)
	require.Equal(t, "Bearer at-new", upstream.lastAuth(), "B 出网用的是 DB 新 AT")
	require.Equal(t, int64(1), refreshCalls.Load(), "B 全程未发生 refresh（收敛靠传播，不靠自愈）")
	require.Equal(t, 1, store.writesN(), "B 不产生新的轮转写（它只是采纳 DB 真值）")
}

// TestDispatcherAppliesRotationGroups V4：`Change{Groups}` 走既有
// `Accounts(gids,false)` → 一次 `InvalidateGroups` 组重载；`notify.Change` 上没有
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
	require.Equal(t, []int64{rotationCodexGroup}, gids, "一次 InvalidateGroups 带上广播组")
	require.Equal(t, 0, rig.clients.calls(), "轮转不是模板/upstream_key 变更，不碰 client 工厂")
}
