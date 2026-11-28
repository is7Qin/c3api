// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/codexproto"
	"github.com/is7qin/c3api/internal/domain"
)

// ---------------------------------------------------------------------------
// mock 上游：usage 端点（ChatGPT 面 wham/usage——固定 SDK 官方端点
// https://chatgpt.com/backend-api/wham/usage，test transport 仅 host 重写保留官方 path）
// ---------------------------------------------------------------------------

// usageUpstreamCapture usage 端点 mock：可编程响应序列 + 并发计数（in-flight
// 峰值）+ 可阻塞（release 非 nil 时 handler 收包后才响应——并发节流测试用）。
type usageUpstreamCapture struct {
	mu      sync.Mutex
	calls   int
	con     int
	maxCon  int
	paths   []string
	steps   []codexUpstreamStep
	last    codexUpstreamStep
	release chan struct{}
}

func newUsageUpstream(t *testing.T, steps ...codexUpstreamStep) (*httptest.Server, *usageUpstreamCapture) {
	t.Helper()
	c := &usageUpstreamCapture{last: codexUpstreamStep{status: 500, body: `{}`}}
	if len(steps) > 0 {
		c.steps = steps
		c.last = steps[len(steps)-1]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls++
		c.con++
		if c.con > c.maxCon {
			c.maxCon = c.con
		}
		c.paths = append(c.paths, r.URL.Path)
		step := c.last
		if len(c.steps) > 0 {
			step = c.steps[0]
			c.steps = c.steps[1:]
			c.last = step
		}
		release := c.release
		c.mu.Unlock()
		if release != nil {
			<-release
		}
		c.mu.Lock()
		c.con--
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		_, _ = w.Write([]byte(step.body))
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func (c *usageUpstreamCapture) callsN() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *usageUpstreamCapture) maxConcurrent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxCon
}

func (c *usageUpstreamCapture) path(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths[i]
}

// usageCred 构造 usage 测试凭据（PAT——零 refresh 机制，纯 usage 面）。
func usageCred(accountID int64, baseURL string) *domain.AccountCredential {
	return &domain.AccountCredential{AccountID: accountID, PATKey: "pat-usage", FailureEpoch: 1}
}

// usageOKBody 标准 usage 成功响应（全形态——含契约外 approx_*/瞬时布尔/派生
// 状态字段，收敛映射测试用）。
const usageOKBody = `{
  "plan_type": "chatgpt-plus",
  "rate_limit": {
    "allowed": true,
    "limit_reached": false,
    "primary_window": {
      "used_percent": 42,
      "limit_window_seconds": 3600,
      "reset_after_seconds": 900,
      "reset_at": 1720000000
    }
  },
  "credits": {
    "has_credits": true,
    "unlimited": false,
    "overage_limit_reached": false,
    "balance": "12.50",
    "approx_local_messages": [{"k": "v"}],
    "approx_cloud_messages": [1, 2, 3]
  },
  "spend_control": {
    "reached": false,
    "individual_limit": {
      "limit": "100.00",
      "used": "30.00",
      "remaining": "70.00",
      "used_percent": 30,
      "remaining_percent": 70
    }
  },
  "rate_limit_reached_type": {"type": "rate_limit_reached", "details": "default"}
}`

// TestCodexUsageSnapshotTTL TTL 命中语义：首拉 1 次上游 → 滚动 N 次 0 次 →
// 过期重拉（时间注入——直接拨旧 e.usageAt，禁 sleep）。命中路径零分配
// ：篡改 entry.sig 后滚动仍零上游——命中路径不计算 credSig/不重建
// （若计算签名必触发重建 → 重拉）。
func TestCodexUsageSnapshotTTL(t *testing.T) {
	srv, c := newUsageUpstream(t, codexUpstreamStep{status: 200, body: usageOKBody})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := usageCred(1, srv.URL+"/codex/responses")
	ctx := context.Background()

	snap, err := a.GetUsageSnapshot(ctx, cred)
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", snap.PlanType)
	require.Equal(t, 1, c.callsN(), "首拉恰 1 次上游")
	require.Equal(t, "/backend-api/wham/usage", c.path(0), "固定 SDK 官方端点 https://chatgpt.com/backend-api/wham/usage（ChatGPT 面）")

	// 命中路径零分配：篡改 entry.sig——命中路径若计算 credSig 比对必
	// 触发重建重拉（calls → 2）；仍恒 1 = 命中路径不做 sig 拼接/建条目。
	e, err := a.entryFor(cred)
	require.NoError(t, err)
	a.clients.mu.Lock()
	e.sig = credKey{oauthRefresh: "corrupted-sig"}
	a.clients.mu.Unlock()

	for range 5 {
		got, err := a.GetUsageSnapshot(ctx, cred)
		require.NoError(t, err)
		require.Same(t, snap, got, "TTL 内命中返回缓存实例（零上游）")
	}
	require.Equal(t, 1, c.callsN(), "滚动 5 次零上游（sig 被篡改仍零重建——命中路径零分配）")

	// 过期重拉（时间注入：拨旧 usageAt 越过 TTL——禁 sleep；sig 被篡改 →
	// entryFor 重建出新条目）
	e, err = a.entryFor(cred)
	require.NoError(t, err)
	e.usageMu.Lock()
	e.usageAt = time.Now().Add(-a.usageTTL - time.Second)
	e.usageMu.Unlock()

	got, err := a.GetUsageSnapshot(ctx, cred)
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", got.PlanType)
	require.Equal(t, 2, c.callsN(), "TTL 过期后重拉 1 次")
}

// TestCodexUsageSnapshotConcurrencyThrottle 并发节流：20 账号并发 → 上游并发
// ≤8（包级 semaphore；handler 阻塞积满并发后放行——channel 收包，禁 sleep）。
func TestCodexUsageSnapshotConcurrencyThrottle(t *testing.T) {
	srv, c := newUsageUpstream(t, codexUpstreamStep{status: 200, body: usageOKBody})
	c.release = make(chan struct{})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	ctx := context.Background()

	const n = 20
	var wg sync.WaitGroup
	for i := int64(1); i <= n; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			_, _ = a.GetUsageSnapshot(ctx, usageCred(id, srv.URL+"/codex/responses"))
		}(i)
	}
	// 等 semaphore 饱和（8 个 in-flight 积住）——channel 信号 + 超时兜底
	deadline := time.After(5 * time.Second)
	for c.maxConcurrent() < usageFetchConcurrency {
		select {
		case <-deadline:
			t.Fatalf("usage 上游并发未达 semaphore 上限（当前 %d）", c.maxConcurrent())
		case <-time.After(time.Millisecond):
		}
	}
	close(c.release) // 放行全部 in-flight
	wg.Wait()

	require.Equal(t, usageFetchConcurrency, c.maxConcurrent(), "上游并发 ≤8（semaphore 有界）")
	require.Equal(t, n, c.callsN(), "20 账号各拉 1 次")
}

// TestCodexUsageSnapshotFailureCooldown 失败冷却（gate Major 2）：500 →
// ErrUpstream + 冷却内 N 次调用 0 次上游 → 冷却后重试成功（时间注入拨旧
// usageErrAt，禁 sleep）。
func TestCodexUsageSnapshotFailureCooldown(t *testing.T) {
	srv, c := newUsageUpstream(t,
		codexUpstreamStep{status: 500, body: `{"error":{"message":"boom"}}`},
		codexUpstreamStep{status: 200, body: usageOKBody},
	)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := usageCred(1, srv.URL+"/codex/responses")
	ctx := context.Background()

	_, err := a.GetUsageSnapshot(ctx, cred)
	require.ErrorIs(t, err, ErrUpstream, "500 → ErrUpstream 分类")
	require.Equal(t, 1, c.callsN())

	for range 3 {
		_, err := a.GetUsageSnapshot(ctx, cred)
		require.ErrorIs(t, err, ErrUpstream, "冷却内直接返回分类错误（零上游）")
	}
	require.Equal(t, 1, c.callsN(), "冷却内 3 次调用 0 次上游")

	// 失败不缓存错误体：冷却只存**分类结果**（类型 + 旧哨兵两层同链，见 codex.go
	// 文件头「usage 错误面」）——不是上游 body 错误。用 As + Is 两种判定一起钉，
	// 而不是比较值相等：分类结果是包装后的链，值相等会把"包装"本身判成回归。
	e, err := a.entryFor(cred)
	require.NoError(t, err)
	e.usageMu.Lock()
	require.Nil(t, e.usage, "失败不写快照缓存")
	require.ErrorIs(t, e.usageErr, ErrUpstream, "冷却只存分类哨兵")
	var cached *codexproto.Error
	require.ErrorAs(t, e.usageErr, &cached, "冷却只存分类类型（消费方据此判 Kind）")
	require.Equal(t, codexproto.ErrKindUpstream, cached.Kind)
	// 冷却后重试（时间注入：拨旧 usageErrAt 越过冷却——禁 sleep）
	e.usageErrAt = time.Now().Add(-a.usageCooldown - time.Second)
	e.usageMu.Unlock()

	snap, err := a.GetUsageSnapshot(ctx, cred)
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", snap.PlanType, "冷却后重试 1 次成功")
	require.Equal(t, 2, c.callsN())
	// 成功清冷却态（死状态不留）：冷却哨兵随成功归零
	e, err = a.entryFor(cred)
	require.NoError(t, err)
	e.usageMu.Lock()
	require.True(t, e.usageErrAt.IsZero(), "成功路径清空冷却起点")
	require.Nil(t, e.usageErr, "成功路径清空冷却哨兵")
	e.usageMu.Unlock()
}

// TestCodexUsageSnapshotCancelNoCooldown ctx 取消短路（task review
// 2026-08-18 Important 1）：在途拉取被取消 → 不写 60s 冷却（后续立即调用仍
// 可发起上游，不锁死账号）、返回 context.Canceled 本身（保留取消身份，不
// 误归 ErrUpstream）。首请求挂起靠 channel 闸门（禁 sleep）。
func TestCodexUsageSnapshotCancelNoCooldown(t *testing.T) {
	var (
		mu        sync.Mutex
		calls     int
		firstDone = make(chan struct{})
		release   = make(chan struct{}) // 首请求挂起闸门（测试确认取消后放行）
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			close(firstDone)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(usageOKBody))
	}))
	t.Cleanup(srv.Close)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := usageCred(1, srv.URL+"/codex/responses")

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-firstDone
		cancel() // 取消在途请求
	}()
	_, err := a.GetUsageSnapshot(ctx, cred)
	require.ErrorIs(t, err, context.Canceled, "取消身份保留（不误归 ErrUpstream）")
	e, err := a.entryFor(cred)
	require.NoError(t, err)
	e.usageMu.Lock()
	require.True(t, e.usageErrAt.IsZero(), "取消不写 60s 冷却")
	e.usageMu.Unlock()
	close(release) // 放行挂起的首请求（其响应随连接取消丢弃）

	snap, err := a.GetUsageSnapshot(context.Background(), cred)
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", snap.PlanType)
	mu.Lock()
	require.Equal(t, 2, calls, "取消后立即调用仍可发起上游（未锁死）")
	mu.Unlock()
}

// TestCodexUsageSnapshotSameAccountSingleflight 同账号**同代际** N 并发首拉 ⇒
// 上游**恰 1 次**（S4a：设计 §5.1 的单飞键 = `(accountID, K)`，§5.2 上界表
// "同键并发 N 次 ⇒ 1 次"）。
//
// S4a 之前这条用例断言的是"上游恰 8 次"（semaphore 容量）——因为当时只有
// semaphore + 双检：双检只能拦住"已经写好结果"的重复，拦不住 8 个请求同时通过
// 双检、一起阻塞在**尚未返回**的首拉上（实测就是 8 次上游）。现在由在飞表去重，
// 双检保留（等槽期间前一位 leader / 别的代际可能已经写好结论）。
func TestCodexUsageSnapshotSameAccountSingleflight(t *testing.T) {
	srv, c := newUsageUpstream(t, codexUpstreamStep{status: 200, body: usageOKBody})
	c.release = make(chan struct{}) // handler 积住直至放行
	release := sync.OnceFunc(func() { close(c.release) })
	t.Cleanup(release) // 失败路径（t.Fatal 提前退出）先释放闸门——挂起 handler 不阻塞 httptest Close
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	cred := usageCred(1, srv.URL+"/codex/responses")
	ctx := context.Background()

	const n = 20
	results := make([]*domain.CodexUsageSnapshot, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = a.GetUsageSnapshot(ctx, cred)
		}(i)
	}
	// 等 leader 到达上游（channel 信号 + 超时兜底），再放行——follower 全在等它。
	deadline := time.After(5 * time.Second)
	for c.callsN() == 0 {
		select {
		case <-deadline:
			t.Fatalf("usage 上游未收到 leader 请求")
		case <-time.After(time.Millisecond):
		}
	}
	require.Equal(t, 1, c.maxConcurrent(), "只有 leader 打上游（follower 不占并发额度）")
	release()
	wg.Wait()

	require.Equal(t, 1, c.callsN(), "同 (accountID, K) N 并发 ⇒ 上游恰 1 次")
	for i := range n {
		require.NoError(t, errs[i])
		require.Same(t, results[0], results[i], "全部拿到同一份观测实例（TTL 命中/单飞共享）")
	}
}

// TestCodexUsageSnapshotHTTP401Classification usage 面 401 分类边界（SDK PAT
// 判死上线后）：非致命 401（无判死标记——上游未宣告凭证死亡）→ ErrUpstream，
// 不从状态码反推鉴权结论（网关侧 401 特判已随 SDK classifyAT401 接管
// PAT 而退役）；致命 401（token_revoked 判死标记）→ SDK 内分类产出
// AuthPermanentlyRevokedError → IsFatal 统一判定 → ErrAuthExpired。
func TestCodexUsageSnapshotHTTP401Classification(t *testing.T) {
	t.Run("non_fatal_401_upstream", func(t *testing.T) {
		srv, c := newUsageUpstream(t, codexUpstreamStep{status: 401, body: `{"error":{"message":"invalid token"}}`})
		a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})

		_, err := a.GetUsageSnapshot(context.Background(), usageCred(1, srv.URL+"/codex/responses"))
		require.ErrorIs(t, err, ErrUpstream, "非致命 401 归上游面（鉴权结论唯一来源 = SDK 致命分类）")
		require.Equal(t, 1, c.callsN())
	})
	t.Run("fatal_401_auth_expired", func(t *testing.T) {
		srv, _ := newUsageUpstream(t, codexUpstreamStep{status: 401, body: `{"error":{"code":"token_revoked"}}`})
		a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})

		_, err := a.GetUsageSnapshot(context.Background(), usageCred(2, srv.URL+"/codex/responses"))
		require.ErrorIs(t, err, ErrAuthExpired, "致命 401 经 SDK 判死走统一 fatal 判定")
	})
}

// TestCodexUsageSnapshotEntryErrAuthExpired 入口错误分类：oauth 缺 rt
// （errCredentialIncomplete——凭据不完整）→ ErrAuthExpired（不落 default 归
// ErrUpstream）。
func TestCodexUsageSnapshotEntryErrAuthExpired(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 7, OAuthToken: "at"} // 无 rt 无 PAT
	_, err := a.GetUsageSnapshot(context.Background(), cred)
	require.ErrorIs(t, err, ErrAuthExpired, "oauth 缺 rt 凭据 → ErrAuthExpired（入口错误分类）")
}

// TestCodexUsageSnapshotFatalEntryLifecycle fatal 的两件事必须分开钉住（混在一条
// 用例里会互相掩盖——`FatalPrepared` 改成两档都摘条目之后，旧用例的"毒化态保留"
// 前提已经不存在）：
//
//	① 额度面遇到凭据失效类响应：`classifyUsageErr` 只做纯判定（ErrAuthExpired），
//	   账号级动作与条目摘除都来自 **SDK 的判死回调**（buildAuth 的
//	   WithOnAuthFatal → reportFatal → reportCredentialEvent 的 evict 分支），
//	   不是额度面自己做的。
//	② FatalPrepared（WS 判死帧）两档都摘条目：条目消失、库存量不变
//	   （围栏拒，fail-closed）；随后额度面按库里当前 K **重建**条目再拉一次——
//	   第二次机会只能来自重建。
func TestCodexUsageSnapshotFatalEntryLifecycle(t *testing.T) {
	// ① 额度面的凭据失效面。
	t.Run("usage_face_fatal_401", func(t *testing.T) {
		srv, c := newUsageUpstream(t, codexUpstreamStep{status: 401, body: `{"error":{"code":"token_invalidated"}}`})
		store := &configRevisionStore{acct: newCodexAccountForRetry(1, 1)}
		failer := &retryFakeFailer{}
		a := NewCodex(NewFailureHandler(FailureDeps{Store: store, Failer: failer, Latch: newRetryFakeLatch()}),
			testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
		cred := oauthCredWithRev(1, "at-ok", "rt-ok", 1)

		_, err := a.GetUsageSnapshot(context.Background(), cred)
		require.ErrorIs(t, err, ErrAuthExpired, "判死码 401 → IsFatal 纯判定 ⇒ ErrAuthExpired")
		require.Equal(t, 1, c.callsN(), "判死不重试（零轮转、零重试）")

		// 账号级动作恰一次，且**来自 SDK 判死回调**：回调带条目当前 K（凭据自身的
		// 证据），围栏按 K=1 命中 ⇒ 库里落下禁用。额度面的分类层不产生第二次。
		require.Equal(t, 1, failer.calls, "恰一次账号级动作（不是两次：分类层不上报）")
		require.Equal(t, []int64{1}, store.gotExpect, "回调带条目当前 K（不是凭据快照以外的值）")
		require.NotNil(t, store.acct.FailedAt, "判死回调是账号级的：库里落禁用")

		// 条目也被**同一条回调**摘掉（reportFatal 的 evict=true）。实测确认：额度面
		// 走不通"零副作用"——摘除站点唯一，就在 reportCredentialEvent 的 evict 分支，
		// 触发者是 SDK 的 notifyAuthFatal，不是 classifyUsageErr。
		require.Nil(t, a.clients.Get(1), "摘除来自判死回调（SDK notifyAuthFatal → reportFatal）")

		// 分类层是纯函数：再喂同一 fatal 走一遍分类，不产生任何状态变化。
		require.ErrorIs(t, classifyUsageErr(&codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated"}),
			ErrAuthExpired)
		require.Equal(t, 1, failer.calls, "classifyUsageErr 不上报")
		require.Nil(t, a.clients.Get(1), "classifyUsageErr 不摘条目")

		// 后果（原用例断言的"fatal 后仍命中冷却、零上游"已不成立）：冷却态挂在条目
		// 上，条目被摘 ⇒ 下一次调用重建条目、重新打一次上游。非致命错误的冷却语义
		// 由 TestCodexUsageSnapshotFailureCooldown 钉住（那条路径不摘条目）。
		_, err = a.GetUsageSnapshot(context.Background(), cred)
		require.ErrorIs(t, err, ErrAuthExpired)
		require.Equal(t, 2, c.callsN(), "条目已摘 ⇒ 冷却态随之消失，下一次调用重新打上游")
	})

	// ② FatalPrepared 的摘除语义 + 额度面重建。
	t.Run("fatal_prepared_evicts_then_rebuild", func(t *testing.T) {
		srv, c := newUsageUpstream(t, codexUpstreamStep{status: 200, body: usageOKBody})
		store := &configRevisionStore{acct: newCodexAccountForRetry(1, 1)}
		failer := &retryFakeFailer{}
		a := NewCodex(NewFailureHandler(FailureDeps{Store: store, Failer: failer, Latch: newRetryFakeLatch()}),
			testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
		ctx := context.Background()
		cred := oauthCredWithRev(1, "at-ok", "rt-ok", 1)
		prep, err := a.Prepare(cred)
		require.NoError(t, err)
		poisoned := prep.entry.auth

		// 管理面把库里的 K 推到 2，但**没有**请求 Prepare ⇒ 判死帧按"观测同代"走
		// 毒化档；围栏按 K 不等拒（fail-closed），库存量不变。
		store.acct.IdentityRevision = 2
		fatal := &codexsdk.RefreshOAuthError{Code: "refresh_token_invalidated", Raw: []byte(`{}`)}
		a.FatalPrepared(prep, fatal)
		require.Nil(t, store.acct.FailedAt, "围栏拒 ⇒ 库不改（fail-closed）")
		require.Empty(t, store.gotExpect, "K 不等 ⇒ 连 CAS 都不该尝试")
		require.Empty(t, failer.calls)

		// 毒化面留在那一版 Auth 上（在飞请求快速失败），但条目不再被路由到。
		_, aerr := poisoned.Authorization(ctx)
		require.Error(t, aerr, "同代档毒化它自己那一版 Auth")
		require.Nil(t, a.clients.Get(1), "FatalPrepared 两档都摘条目（毒化态不独占账号）")

		// 第二次机会：额度面按库里当前 K 重建条目、重新拉一次上游（不再命中毒化态）。
		snap, err := a.GetUsageSnapshot(ctx, oauthCredWithRev(1, "at-ok", "rt-ok", 2))
		require.NoError(t, err, "重建出的条目未中毒化态")
		require.Equal(t, "chatgpt-plus", snap.PlanType)
		require.Equal(t, 1, c.callsN(), "重建后额度面照常工作（一次上游）")
		rebuilt := a.clients.Get(1)
		require.NotNil(t, rebuilt)
		require.Equal(t, int64(2), rebuilt.srcRev.Load(), "新条目按库里当前 K 建")
		require.NotSame(t, prep.entry, rebuilt, "不是那条毒化条目")

		// 重建后这条连接可以重新得出结论：同代证据 ⇒ 上报 K=2 被围栏接受。
		fresh, err := a.Prepare(oauthCredWithRev(1, "at-ok", "rt-ok", 2))
		require.NoError(t, err)
		a.FatalPrepared(fresh, fatal)
		require.NotNil(t, store.acct.FailedAt, "重建后的条目能落下判决（第二次机会有效）")
		require.Equal(t, []int64{2}, store.gotExpect, "围栏用当前代 K=2")
		require.Equal(t, 1, failer.calls)
	})
}

// TestCodexUsageSnapshotConvergence 收敛映射（白名单）：approx_*/瞬时布尔/
// 派生状态不进契约；每块 nil → omitempty；ResetAt Unix 秒 → RFC3339；零值
// 守卫：ResetAt 0 → nil 不出字段、Balance 空串 → nil 不出字段。
func TestCodexUsageSnapshotConvergence(t *testing.T) {
	srv, _ := newUsageUpstream(t,
		codexUpstreamStep{status: 200, body: usageOKBody},
		codexUpstreamStep{status: 200, body: `{"plan_type":"plan"}`},
		codexUpstreamStep{status: 200, body: `{"rate_limit":{"primary_window":{"used_percent":50}},"credits":{"balance":""}}`},
	)
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	ctx := context.Background()

	snap, err := a.GetUsageSnapshot(ctx, usageCred(1, srv.URL+"/codex/responses"))
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", snap.PlanType)
	require.NotNil(t, snap.RateLimit)
	require.Equal(t, 42, snap.RateLimit.UsedPercent)
	require.NotNil(t, snap.RateLimit.ResetAt)
	require.Equal(t, time.Unix(1720000000, 0).UTC(), *snap.RateLimit.ResetAt, "SDK Unix 秒 → time.Time")
	require.NotNil(t, snap.Credits)
	require.NotNil(t, snap.Credits.Balance)
	require.Equal(t, "12.50", *snap.Credits.Balance, "金额字符串不解析")
	require.NotNil(t, snap.SpendControl)
	require.Equal(t, "100.00", snap.SpendControl.Limit)
	require.Equal(t, "30.00", snap.SpendControl.Used)
	require.Equal(t, "70.00", snap.SpendControl.Remaining)
	require.Equal(t, 30, snap.SpendControl.UsedPercent)
	require.Equal(t, 70, snap.SpendControl.RemainingPercent)

	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	body := string(raw)
	for _, banned := range []string{
		"approx", "has_credits", "unlimited", "overage_limit_reached",
		"allowed", "limit_reached", "reached", "rate_limit_reached_type", "details",
	} {
		require.NotContains(t, body, banned, "契约外字段（%s）不得出现", banned)
	}
	require.Equal(t, "2024-07-03T09:46:40Z", gjson.GetBytes(raw, "rate_limit.reset_at").String(), "ResetAt RFC3339")

	// nil 块 omitempty：第二账号响应无 credits/spend_control → 不出字段
	sparse, err := a.GetUsageSnapshot(ctx, usageCred(2, srv.URL+"/codex/responses"))
	require.NoError(t, err)
	require.Nil(t, sparse.RateLimit)
	require.Nil(t, sparse.Credits)
	require.Nil(t, sparse.SpendControl)
	raw2, err := json.Marshal(sparse)
	require.NoError(t, err)
	require.Equal(t, `{"plan_type":"plan"}`, string(raw2), "nil 块 omitempty（零填充）")

	// 零值守卫：ResetAt 0（上游主窗口省略）→ RateLimit 块非 nil 但 reset_at
	// 字段不出现；Balance 空串 → credits 块整体不出（无虚假 0001-01-01/""）。
	zero, err := a.GetUsageSnapshot(ctx, usageCred(3, srv.URL+"/codex/responses"))
	require.NoError(t, err)
	require.NotNil(t, zero.RateLimit)
	require.Nil(t, zero.RateLimit.ResetAt, "ResetAt 0 → nil（不出字段）")
	require.Nil(t, zero.Credits, "Balance 空串 → credits 块 nil（不出字段）")
	raw3, err := json.Marshal(zero)
	require.NoError(t, err)
	body3 := string(raw3)
	require.Contains(t, body3, `"used_percent":50`)
	require.NotContains(t, body3, "reset_at", "零值 ResetAt 不出字段（虚假 0001-01-01 不外泄）")
	require.NotContains(t, body3, "balance", "空串 Balance 不出字段")
	require.NotContains(t, body3, "0001-01-01", "零值时间戳零填充不外泄")
}

// TestCodexUsageSnapshotEntryRebuildClears 凭据 sig 变化 + TTL 状态机：TTL
// 新鲜（命中路径零分配）→ 快照为账号级视图，直接命中缓存（零重建零
// 重拉）；TTL 过期 + sig 变化 → entry 重建 → 快照缓存随新条目清除 → 重拉。
func TestCodexUsageSnapshotEntryRebuildClears(t *testing.T) {
	srv, c := newUsageUpstream(t, codexUpstreamStep{status: 200, body: usageOKBody})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})
	ctx := context.Background()
	base := usageCred(1, srv.URL+"/codex/responses")

	_, err := a.GetUsageSnapshot(ctx, base)
	require.NoError(t, err)
	require.Equal(t, 1, c.callsN())

	changed := usageCred(1, srv.URL+"/codex/responses")
	changed.PATKey = "pat-changed" // sig 变化
	snap, err := a.GetUsageSnapshot(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", snap.PlanType)
	require.Equal(t, 1, c.callsN(), "TTL 内凭据变化 → 命中缓存（快照为账号级视图——零重建零重拉）")

	// TTL 过期 + sig 变化 → 重建条目（usage 随新条目清除）→ 重拉
	e, err := a.entryFor(base)
	require.NoError(t, err)
	e.usageMu.Lock()
	e.usageAt = time.Now().Add(-a.usageTTL - time.Second)
	e.usageMu.Unlock()
	snap, err = a.GetUsageSnapshot(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, "chatgpt-plus", snap.PlanType)
	require.Equal(t, 2, c.callsN(), "TTL 过期 + sig 变化 → 重建重拉")
}

// TestClassifyUsageErr 错误分类纯判定矩阵（gate Major 3——边界单一原则零副作
// 用）：fatal 五类 → ErrAuthExpired（含信封链穿透，鉴权面真相唯一来源 = SDK
// 致命分类）；RefreshError/全部 *HTTPError（含非致命 401）/网络 → ErrUpstream。
func TestClassifyUsageErr(t *testing.T) {
	require.ErrorIs(t, classifyUsageErr(&codexsdk.RefreshOAuthError{Code: "invalid_grant"}), ErrAuthExpired)
	require.ErrorIs(t, classifyUsageErr(&codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated"}), ErrAuthExpired)
	require.ErrorIs(t, classifyUsageErr(&codexsdk.AccountDisabledError{Detail: "payment required"}), ErrAuthExpired)
	require.ErrorIs(t, classifyUsageErr(&codexsdk.CallbackDeliveryError{}), ErrAuthExpired)
	// 信封链穿透（fmt.Errorf %w 包装后仍命中）
	require.ErrorIs(t, classifyUsageErr(fmt.Errorf("codexsdk: 获取鉴权信息失败: %w", &codexsdk.RefreshOAuthError{Code: "x"})), ErrAuthExpired)

	require.ErrorIs(t, classifyUsageErr(&codexsdk.RefreshError{Attempts: 3, Err: errors.New("net")}), ErrUpstream, "RefreshError 不在 fatal 集")
	require.ErrorIs(t, classifyUsageErr(&codexsdk.HTTPError{StatusCode: 500, Raw: []byte(`{}`)}), ErrUpstream)
	require.ErrorIs(t, classifyUsageErr(&codexsdk.HTTPError{StatusCode: 401, Raw: []byte(`{}`)}), ErrUpstream, "非致命 401 归上游面（特判已退役）")
	require.ErrorIs(t, classifyUsageErr(&codexsdk.HTTPError{StatusCode: 403, Raw: []byte(`{}`)}), ErrUpstream, "非 401 HTTPError 仍归 ErrUpstream")
	require.ErrorIs(t, classifyUsageErr(errors.New("network error")), ErrUpstream)
}
