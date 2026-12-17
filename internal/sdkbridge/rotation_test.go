// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// ---------------------------------------------------------------------------
// §1：WithOnTokenRotated → account_ext 部分更新回写（RotationStore 落库面）
// ---------------------------------------------------------------------------

// fakeRotationStore 轮转回写替身：记录 (accountID, at, rt, expiresAt) 调用序
// 列；err 注入失败（链接管测试）；delay 模拟一次**慢回写**（V18：写耗时接近/超过
// 回写预算，用来证明广播不吃回写的余量）。
type fakeRotationStore struct {
	mu    sync.Mutex
	calls []rotationCall
	err   error
	delay time.Duration
}

type rotationCall struct {
	accountID      int64
	sourceRevision int64
	// expectedAT 是 CAS 谓词里的**旧 AT**（spec credential-rotation-propagation §N3）：
	// 用当前轮转材料里的 AT，不是新 AT。
	expectedAT string
	at, rt     string
	expiresAt  *time.Time
}

func (f *fakeRotationStore) WriteOAuthRotationCAS(ctx context.Context, w domain.RotationWrite) error {
	// 慢回写**在锁外**睡：模拟"语句已经发出去了，本地只是等结果"——ctx 到期也不
	// 中断（真实 PG 连接会返回超时，但那份差异与本用例要钉的预算隔离无关）。
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, rotationCall{
		accountID: w.AccountID, sourceRevision: w.ExpectedIdentityRevision,
		expectedAT: w.ExpectedAccessToken, at: w.AccessToken, rt: w.RefreshToken,
		expiresAt: w.ExpiresAt,
	})
	return f.err
}

func (f *fakeRotationStore) snapshot() []rotationCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rotationCall(nil), f.calls...)
}

// rotationUpstream 401 轮转 mock：按 Authorization 值区分——旧 at → 401（非
// 判死 token_expired，触发 SDK 自动轮转）；其余 → 200 成功响应。与
// TestCodex401RotationSuccess 的计数法区别：并发测试下按凭据判别确定性。
type rotationUpstream struct {
	mu     sync.Mutex
	calls  int
	auths  []string
	URL    string
	onCall func() // 测试钩子：每次命中上游时（互斥区外）调用，单飞屏障用
}

func newRotationUpstream(t *testing.T, atOld string) *rotationUpstream {
	t.Helper()
	u := &rotationUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		u.mu.Lock()
		u.calls++
		u.auths = append(u.auths, auth)
		hook := u.onCall
		u.mu.Unlock()
		if auth != "Bearer "+atOld {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(okImageResponse))
			return
		}
		// onCall 仅在旧 at 首拨（401 路径）触发：重试携带新 at，若也计入会把单飞屏障
		// 提前喂满 → 漏掉尚未拿到 401 的客户端 → 触发二次 refresh → 屏障永远等不到 N 而
		// 死锁（CI/低并行度必现）。屏障须只对齐「N 个不同客户端的首拨 401」。
		if hook != nil {
			hook()
		}
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"code":"token_expired"}}`))
	}))
	u.URL = srv.URL
	t.Cleanup(srv.Close)
	return u
}

func (u *rotationUpstream) auth(i int) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.auths[i]
}

// TestCodexRotationWritebackPersists 轮转回写落库面：401 非判死 → SDK 自动轮
// 转 → 回调 → RotationStore 收到 (at-new, rt-new, **旧 expiry 保旧**——构造
// 时凭据携带值)；不重建缓存（条目实例保留——回调写回的是本 Auth 内部已更新
// 的状态）；后续请求直接用新 at 不重复 refresh。
func TestCodexRotationWritebackPersists(t *testing.T) {
	up := newRotationUpstream(t, "at-old")
	refresh := newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	store := &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{Store: store})

	cred := oauthCred(7, "at-old", "rt-1")
	expires := cred.OAuthExpiresAt

	img, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	require.Len(t, img.Data, 2)

	calls := store.snapshot()
	require.Len(t, calls, 1, "每次轮转恰一次回写")
	require.Equal(t, int64(7), calls[0].accountID)
	require.Equal(t, "at-new", calls[0].at)
	require.Equal(t, "rt-new", calls[0].rt)
	require.NotNil(t, calls[0].expiresAt, "expiry 保旧：回调无 expiry，携带构造时旧值")
	require.True(t, calls[0].expiresAt.Equal(*expires), "codex_oauth_expires_at 保旧——防 ClearX 清空回归")

	// 不重建缓存：条目保留（回调写回的是本 Auth 内部已更新状态）
	e := a.clients.Get(7)
	require.NotNil(t, e, "条目保留（不重建不剔除）")

	// 后续请求直接用新 at（零额外 refresh）
	_, err = a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	require.Equal(t, "Bearer at-new", up.auth(1), "轮转后新 at 生效（内存缓存）")
	require.Equal(t, 1, refresh.callsN(), "不重建缓存——新 at 直接复用，零额外 refresh")
	require.Len(t, store.snapshot(), 1, "第二次请求无轮转 → 无新回写")
}

// TestCodexRotationWritebackMissingRefreshKeepsOldRT 响应缺 refresh_token →
// SDK 回调保留旧 rt（doRefresh 仅 rt 非空才覆盖——auth_oauth.go:257-267）→
// 盲写不落空（store 收到旧 rt，非空）。
func TestCodexRotationWritebackMissingRefreshKeepsOldRT(t *testing.T) {
	up := newRotationUpstream(t, "at-old")
	// refresh 响应缺 refresh_token（auth_oauth.go:402-406 字段均可选）
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new"}`})
	store := &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{Store: store})

	cred := oauthCred(7, "at-old", "rt-1")

	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	calls := store.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, "at-new", calls[0].at)
	require.Equal(t, "rt-1", calls[0].rt, "缺 refresh_token → 回调收到保留旧 rt——盲写不落空")
}

// rotationUpstream401Always 恒 401 mock（新旧 at 一律 401 非判死码）——每次
// 请求都触发 refresh（重试投递测试用）。
type rotationUpstream401Always struct {
	mu    sync.Mutex
	calls int
	URL   string
}

func newRotationUpstream401Always(t *testing.T) *rotationUpstream401Always {
	t.Helper()
	u := &rotationUpstream401Always{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.calls++
		u.mu.Unlock()
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"code":"token_expired"}}`))
	}))
	u.URL = srv.URL
	t.Cleanup(srv.Close)
	return u
}

func (u *rotationUpstream401Always) callsN() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

// TestCodexRotationWritebackSingleFlight 并发单飞不重复回写：N 并发请求共享
// 一次 SDK 单飞 refresh（同账号轮转回调串行——auth_oauth.go:217-244）→
// RotationStore 恰一次写入。
func TestCodexRotationWritebackSingleFlight(t *testing.T) {
	const n = 8
	up := newRotationUpstream(t, "at-old")
	// 并发屏障置于**上游**：旧 at 首拨的每次上游命中都阻塞，直到 N 路全部到齐后
	// 一并放行 → N 路同时收到 401、同时进入单飞，由 SDK 去重成一次 refresh。
	//
	// 不把屏障放在 refresh 服务器上「等 N 个上游到达」：它无法观测「客户端已 join」，
	// 在低并行度/CI 下会出现「第 N 路到达时尚未 join」的竞态 → 触发二次 refresh →
	// 屏障凑不齐 N 而每轮各等 10s（GOMAXPROCS=1 曾 100% 复现 30s 失败）。上游同时放行
	// 使 N 路进入单飞的时间差仅微秒级，远小于一次 refresh 往返（毫秒级），稳健。
	var arrived atomic.Int64
	release := make(chan struct{})
	up.onCall = func() {
		if arrived.Add(1) == int64(n) {
			close(release)
		}
		select {
		case <-release:
		case <-time.After(10 * time.Second): // 超时兜底放行防死锁
		}
	}
	var refreshCalls atomic.Int64
	rsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		// 拉长单飞 leader 的 refresh，使其远大于 N 路进入单飞的微秒级时间差：
		// 否则本地 httptest 子毫秒即返回，落后者会在 leader 完成后再起一次 refresh
		// → 计数 >1（GOMAXPROCS 受限时必现）。真实 refresh 是毫秒级网络往返，本延迟
		// 即对齐该量级，让 8 路都并入同一次单飞。
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-new"}`))
	}))
	t.Cleanup(rsrv.Close)
	t.Setenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE", rsrv.URL)
	store := &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{Store: store})

	cred := oauthCred(7, "at-old", "rt-1")

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "请求 %d 必须成功（单飞共享轮转结果）", i)
	}
	require.Equal(t, int64(1), refreshCalls.Load(), "单飞恰一次 refresh")
	require.Len(t, store.snapshot(), 1, "并发单飞不重复回写——同账号轮转回调串行")
}

// TestCodexRotationWritebackFailureD4Fatal 回写失败 → 链接管：回调 panic
// → SDK recover → pending 重试投递（同一 (at, rt) 幂等重试）→ 连续失败达阈
// 值（默认 3）→ CallbackDeliveryError fatal → 统一回调单次上报（fail-closed：
// 令牌无法持久化 = 账号失效信号）。
func TestCodexRotationWritebackFailureD4Fatal(t *testing.T) {
	up := newRotationUpstream401Always(t) // 恒 401：每次请求首拨都触发 refresh → deliverPendingRotate 重试投递
	newCodexMockRefresh(t,
		codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`},
		codexUpstreamStep{status: 200, body: `{"access_token":"at-new2","refresh_token":"rt-new2"}`},
	)
	handler := &recordingHandler{}
	store := &fakeRotationStore{err: errors.New("db down")}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{Store: store})

	cred := oauthCred(7, "at-old", "rt-1")

	// R1：refresh run1 回调失败（fail，pending，本次 at 放行）→ 401 重试
	// 防重试风暴不再 refresh → HTTPError 401（回写失败不阻塞请求——语义）
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err)
	var he *codexsdk.HTTPError
	require.True(t, errors.As(err, &he), "R1 未达阈值：HTTPError 401 透传（回调失败不阻塞请求）")
	require.Len(t, store.snapshot(), 1, "R1 回调失败一次（pending 未交付）")
	require.Empty(t, handler.snapshot(), "R1 不触发 fatal 上报")

	// R2：refresh run2 先 deliverPendingRotate（fail）→ 新回调失败（fail
	// ≥ 阈值）→ CallbackDeliveryError fatal → 统一回调单次上报
	_, err = a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.Error(t, err)
	var cd *codexsdk.CallbackDeliveryError
	require.True(t, errors.As(err, &cd), "达阈值 → CallbackDeliveryError 透传")
	require.Equal(t, 3, cd.Attempts)

	calls := handler.snapshot()
	require.Len(t, calls, 1, " fatal 统一上报恰一次（双源去重——OnAuthFatal 与 errors.As 同 fatal）")
	var cd2 *codexsdk.CallbackDeliveryError
	require.True(t, errors.As(calls[0].fatal, &cd2))
	require.Equal(t, int64(7), calls[0].accountID)
	require.Len(t, store.snapshot(), 3, "回调三次失败（run1 新回调 + run2 pending 重试 + run2 新回调）——同一 (at, rt) 幂等重试")
}

// TestCodexRotationWritebackUnwired 回写面未装配（RotationDeps 零值——
// 测试/旧装配形态）：轮转正常进行，回写 no-op 不 panic。
func TestCodexRotationWritebackUnwired(t *testing.T) {
	up := newRotationUpstream(t, "at-old")
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{}) // 未装配 rotate

	cred := oauthCred(7, "at-old", "rt-1")
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err, "未装配回写面不阻断轮转")
	require.Equal(t, "Bearer at-new", up.auth(1))
}

// TestRotationCallExpiryNilPreserved 构造时凭据无 expiry（nil——未知过期）→
// 回写携带 nil（写 NULL 与"未知过期"语义一致，不发明新值）。
func TestRotationCallExpiryNilPreserved(t *testing.T) {
	up := newRotationUpstream(t, "at-old")
	newCodexMockRefresh(t, codexUpstreamStep{status: 200, body: `{"access_token":"at-new","refresh_token":"rt-new"}`})
	store := &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{Store: store})

	cred := &domain.AccountCredential{AccountID: 7, OAuthToken: "at-old", OAuthRefreshToken: "rt-1"}
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	calls := store.snapshot()
	require.Len(t, calls, 1)
	require.Nil(t, calls[0].expiresAt, "无过期信息 → 回写 nil（不发明新值）")
}

// ---------------------------------------------------------------------------
// §3：FatalPrepared（WS 业务判死帧——毒化来源版本 Auth + 单次上报 + 双源去重）
// ---------------------------------------------------------------------------

// TestCodexFatalPreparedPoisonAndDedup 帧判死接线：FatalPrepared → 来源条目 Auth
// 毒化（"观测同代"这一档：在飞请求快速失败——后续 Authorization 恒返回该错误；
// SDK 显式终止不触发 OnAuthFatal）+ 单次上报 + **条目被摘**（观测同代证明不了
// 库里同代，留着毒化态就是判决落不了库、又没人会再判的黑洞）；同一 fatal 再经
// errors.As 二次命中（translateError 路径）→ 仍单次上报（CAS 双源去重：去重位
// 随条目对象走，同一对象上的第二次调用被跳过）。
func TestCodexFatalPreparedPoisonAndDedup(t *testing.T) {
	up, _ := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	cred := oauthCred(7, "at-1", "rt-1")
	_, err := a.GenerateImage(context.Background(), cred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err)
	prep, err := a.Prepare(cred)
	require.NoError(t, err)
	shared := prep.entry.auth

	// 帧判死：token_invalidated 业务事件 → 来源条目的 Auth.Fatal + 上报
	fatal := &codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated", Raw: []byte(`{"type":"error","error":{"code":"token_invalidated"}}`)}
	a.FatalPrepared(prep, fatal)
	require.Len(t, handler.snapshot(), 1, "帧判死上报一次")

	// 毒化发生在"观测同代"这一档：那一版 Auth 恒返回判死错误（在飞请求快速失败）。
	_, authErr := shared.Authorization(context.Background())
	require.Error(t, authErr, "同代档毒化它自己那一版 Auth")
	var ap *codexsdk.AuthPermanentlyRevokedError
	require.True(t, errors.As(authErr, &ap), "毒化面就是这条 fatal（errors.As 可命中）")

	// 但条目不再保留：毒化态留着而判决被围栏拒 = 永久黑洞，第二次机会只能来自重建。
	require.Nil(t, a.clients.Get(7), "同代档也摘条目——不再保留毒化态")

	// 双源去重：同一请求随后把同一 fatal 交给 translateError（errors.As 补报）
	// ⇒ 该条目的去重位已置，仍单次上报。
	require.Error(t, a.translateError(prep.entry, prep.srcRev, prep.failureEpoch, fatal))
	require.Len(t, handler.snapshot(), 1, "双源去重：errors.As 二次命中同一 fatal → 仍单次上报")
}

// TestCodexFatalPreparedNilAndEmpty FatalPrepared 防御：空句柄 / nil 错误 →
// no-op 不 panic。
func TestCodexFatalPreparedNilAndEmpty(t *testing.T) {
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(nil), nil, RotationDeps{})
	require.NotPanics(t, func() {
		a.FatalPrepared(Prepared{}, &codexsdk.AuthPermanentlyRevokedError{Code: "token_revoked"})
		a.FatalPrepared(Prepared{}, nil)
	})
	require.Empty(t, handler.snapshot(), "空句柄/nil 不上报")
}

// TestCodexFatalPreparedDoesNotPoisonReplacement 旧版本的判死帧不得作用于新凭据
// （§3.3b-2 的判别用例）：
//
//	连接 A: Prepare(old) → 取得条目 e_old
//	管理面换凭据 → 请求 B: Prepare(new) 建出 e_new
//	连接 A: 收到 fatal → FatalPrepared(prep_old)
//
// e_old 已不是当前条目 ⇒ 不毒化、不上报、不摘除；账号在新凭据上继续可用。
func TestCodexFatalPreparedDoesNotPoisonReplacement(t *testing.T) {
	up, _ := newCodexUpstream(t, codexUpstreamStep{status: 200, body: okImageResponse})
	defer up.Close()
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})

	oldCred := oauthCred(7, "at-old", "rt-old")
	oldPrep, err := a.Prepare(oldCred)
	require.NoError(t, err)

	// 管理面换凭据（RT 变）：新条目成为当前版本。
	newCred := oauthCred(7, "at-new", "rt-new")
	newPrep, err := a.Prepare(newCred)
	require.NoError(t, err)
	require.NotSame(t, oldPrep.entry, newPrep.entry)

	fatal := &codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated"}
	a.FatalPrepared(oldPrep, fatal)

	require.Empty(t, handler.snapshot(), "旧版本事件不得升级为账号级失效")
	require.Same(t, newPrep.entry, a.clients.Get(7), "当前条目仍是新凭据版本")

	// 新凭据仍可用（新条目的 Auth 没被旧事件的 Fatal 毒化）。
	_, err = a.GenerateImage(context.Background(), newCred, a.DirectEgress(), &domain.ImageGenParams{Model: "gpt-image-2", Prompt: "cat"})
	require.NoError(t, err, "新凭据的 Auth 未被旧版本的判死帧毒化")
	require.Empty(t, handler.snapshot())
}

// TestCodexStaleEntryFatalDoesNotDisableAccount HTTP 面同一约束：旧条目的 fatal
// 经 translateError 回流时按来源版本判定——不得上报、不得摘除新凭据条目。
func TestCodexStaleEntryFatalDoesNotDisableAccount(t *testing.T) {
	handler := &recordingHandler{}
	a := NewCodex(handler.add, testEgressPool(nil), nil, RotationDeps{})

	oldPrep, err := a.Prepare(&domain.AccountCredential{AccountID: 7, PATKey: "pat-old"})
	require.NoError(t, err)
	newPrep, err := a.Prepare(&domain.AccountCredential{AccountID: 7, PATKey: "pat-new"})
	require.NoError(t, err)
	require.NotSame(t, oldPrep.entry, newPrep.entry)

	fatal := &codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated"}
	out := a.translateError(oldPrep.entry, oldPrep.srcRev, oldPrep.failureEpoch, fatal)
	require.ErrorIs(t, out, fatal, "错误本身原样透传（不影响该请求的失败分类）")
	require.Empty(t, handler.snapshot(), "旧版本的 fatal 不得禁用账号")
	require.Same(t, newPrep.entry, a.clients.Get(7), "新凭据条目不被摘除")
}

// TestEvictIfCurrentOnlyDropsSourceEntry 表级判别：evictIfCurrent 只在来源条目
// 仍是当前条目时摘除；指针已被替换 ⇒ no-op（不碰新条目）。
func TestEvictIfCurrentOnlyDropsSourceEntry(t *testing.T) {
	table := NewClientTable()
	oldEntry := &codexEntry{accountID: 7, clients: map[clientKey]*codexsdk.HTTPClient{}}
	newEntry := &codexEntry{accountID: 7, clients: map[clientKey]*codexsdk.HTTPClient{}}
	table.entries[7] = oldEntry
	require.True(t, table.isCurrent(oldEntry))

	// 替换后旧句柄的 evict 不得删除新条目。
	table.entries[7] = newEntry
	require.False(t, table.evictIfCurrent(oldEntry))
	require.Same(t, newEntry, table.Get(7))
	require.True(t, table.evictIfCurrent(newEntry), "当前条目仍可被自己的事件摘除")
	require.Nil(t, table.Get(7))
}
