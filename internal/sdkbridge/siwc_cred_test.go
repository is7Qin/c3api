// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// 本文件锁 SIWC 数据面的三件事（spec §4.1/§5.3）：
//  1. 鉴权入口按**凭据类型**分发（SIWCWithRotation ⇒ 平台面 profile）；
//  2. 条目签名/换代口径不变（子树变化不换代、重登靠 oauth refresh 换代）；
//  3. 轮转回写读**条目槽**的 expiry，绝不传 nil 清列。

// siwcTestCred 构造一份完整的 SIWC 凭据投影（oauth 三列 + siwc 子树）。
//
// 过期时刻取「未来」，因为 SDK 的 `SIWCWithRotation` 只在
// `now + SIWCExpiryMargin < ExpiresAt` 时预置 at；过期/未知会走首请求 refresh（真实
// 网络调用），测试必须避开这条路径。
func siwcTestCred() *domain.AccountCredential {
	exp := time.Now().Add(24 * time.Hour)
	return &domain.AccountCredential{
		AccountID:         7,
		CredentialType:    credential.TypeSIWC,
		OAuthToken:        "siwc-at",
		OAuthRefreshToken: "rt-1",
		OAuthExpiresAt:    &exp,
		CodexAccountID:    "sub-1",
		SIWC: &domain.SIWCCredential{
			ClientID:          "oaiapp_test",
			DeviceID:          "dev-1",
			Scope:             "openid chatgpt.tokens.use.direct",
			RedirectURI:       "http://127.0.0.1:1455/auth/callback",
			IDToken:           "id-token",
			Subject:           "sub-1",
			Email:             "u@example.com",
			EarliestRefreshAt: time.Now().Add(-time.Hour),
		},
	}
}

// newSIWCEntry 构造一个只带签名的条目（不取表锁）：测试离线驱动 buildAuth。
func newSIWCEntry(cred *domain.AccountCredential) *codexEntry {
	e := &codexEntry{accountID: cred.AccountID, sig: credSig(cred)}
	e.srcRev.Store(cred.IdentityRevision)
	// E 是 atomic.Int64（B2：复用路径会单调抬升它）：条目字面量不再能直接赋值。
	e.failureEpoch.Store(cred.FailureEpoch)
	return e
}

// TestCodexSIWCUsesPlatformProfile A13/A14：`siwc` 凭据构造出的 Auth 必须落在
// **OpenAI 平台面**——端点 api.openai.com/v1/responses、只发平台头（无 originator
// 等 codex 伪装头、无 Chatgpt-Account-Id）、请求体走 platformBody（store=false）。
// 反向对照在同一用例里：codex-oauth 仍然打 codex 后端面 + 伪装头。
func TestCodexSIWCUsesPlatformProfile(t *testing.T) {
	type captured struct {
		url    string
		auth   string
		acct   string
		origin string
		body   []byte
	}
	var got captured
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		got = captured{
			url: req.URL.String(), auth: headerValue(req.Header, "Authorization"),
			acct: headerValue(req.Header, "Chatgpt-Account-Id"), origin: headerValue(req.Header, "Originator"),
			body: body,
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n")),
			Request:    req,
		}, nil
	})
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})

	cred := siwcTestCred()
	auth, err := a.buildAuth(cred, newSIWCEntry(cred))
	require.NoError(t, err)

	client := codexsdk.NewHTTPClient(auth, codexsdk.WithTransport(rt))
	resp, err := client.StreamBody(context.Background(),
		[]byte(`{"model":"gpt-5","input":"hi","stream":true,"previous_response_id":"resp_1"}`), codexsdk.Identity{})
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Equal(t, "https://api.openai.com/v1/responses", got.url, "siwc 必须打 OpenAI 平台面端点")
	require.Equal(t, "Bearer siwc-at", got.auth)
	require.Empty(t, got.acct, "平台面不发 Chatgpt-Account-Id")
	require.Empty(t, got.origin, "平台面不发 codex 伪装头 originator")
	require.False(t, boolField(t, got.body, "store"), "platformBody 必须写 store=false")
	require.True(t, boolField(t, got.body, "stream"), "platformBody 必须写 stream=true")
	require.False(t, hasField(got.body, "previous_response_id"), "平台面体规则必须删掉 previous_response_id")
	require.Equal(t, "gpt-5", stringField(t, got.body, "model"))

	// 反向对照：同一 buildAuth 的 codex-oauth 分支面不变（chatgpt 后端面 + 伪装头）。
	oauth := &domain.AccountCredential{
		AccountID: 7, CredentialType: credential.TypeCodexOAuth,
		OAuthToken: "codex-at", OAuthRefreshToken: "rt-1",
	}
	auth2, err := a.buildAuth(oauth, newSIWCEntry(oauth))
	require.NoError(t, err)
	client2 := codexsdk.NewHTTPClient(auth2, codexsdk.WithTransport(rt))
	resp2, err := client2.StreamBody(context.Background(),
		[]byte(`{"model":"gpt-5","input":"hi","stream":true}`), codexsdk.Identity{})
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp2.Body)
	require.NoError(t, resp2.Body.Close())
	require.Equal(t, "https://chatgpt.com/backend-api/codex/responses", got.url, "codex-oauth 面必须不变")
	require.NotEmpty(t, got.origin, "codex 面仍写伪装头 originator")
}

// TestCodexSIWCIncompleteCredentialFails 构造前校验（align codex-oauth 的空 rt 防护）：
// 缺 siwc 子树或空 refresh_token ⇒ `errCredentialIncomplete`（由 clientFor 在锁外上报），
// **不是** panic、也不允许"用一半材料"跑起来。
func TestCodexSIWCIncompleteCredentialFails(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})

	noSubtree := siwcTestCred()
	noSubtree.SIWC = nil
	_, err := a.buildAuth(noSubtree, newSIWCEntry(noSubtree))
	require.ErrorIs(t, err, errCredentialIncomplete, "缺 siwc 子树 ⇒ 凭据不完整")

	noRT := siwcTestCred()
	noRT.OAuthRefreshToken = ""
	_, err = a.buildAuth(noRT, newSIWCEntry(noRT))
	require.ErrorIs(t, err, errCredentialIncomplete, "空 refresh_token ⇒ 凭据不完整")

	// 反向对照：材料齐全 ⇒ 成功（证明上面两条不是"恒失败"）。
	ok := siwcTestCred()
	_, err = a.buildAuth(ok, newSIWCEntry(ok))
	require.NoError(t, err)
}

// TestCodexSIWCEntryReuseFollowsCredSigOnly 评审坑 #1 的回归锚点：条目换代判据只有
// `credSig`（oauth refresh / pat key / codex account id）。
//   - 只改 siwc 子树 + K 前进 ⇒ **复用**同一 Auth（子树不是状态，重建会丢 at 缓存）；
//   - 重登换 rt ⇒ **换代**（新 Auth、新轮转状态）——所以重登的"换代"完全靠
//     oauth refresh 列，而不是 identity revision。
func TestCodexSIWCEntryReuseFollowsCredSigOnly(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	cred := siwcTestCred()

	e1, err := a.clients.Entry(cred.AccountID, credSig(cred), cred.IdentityRevision, cred.FailureEpoch,
		func(e *codexEntry) (codexsdk.Auth, error) { return a.buildAuth(cred, e) })
	require.NoError(t, err)

	// K 前进 + 子树变化（device_id/client_id 换新）但 rt 未变：同一份凭据内容。
	rotated := siwcTestCred()
	rotated.IdentityRevision = 11
	rotated.SIWC.ClientID = "oaiapp_rotated"
	e2, err := a.clients.Entry(rotated.AccountID, credSig(rotated), rotated.IdentityRevision, rotated.FailureEpoch,
		func(e *codexEntry) (codexsdk.Auth, error) { return a.buildAuth(rotated, e) })
	require.NoError(t, err)
	require.Same(t, e1, e2, "同签名（rt 未变）必须复用条目——K 前进不等于换代")
	require.Equal(t, int64(11), e2.srcRev.Load(), "复用时来源 K 必须单调抬升（轮转回写按新 K 落库）")

	// 重登：rt 换新 ⇒ 签名变化 ⇒ 换代。
	relogin := siwcTestCred()
	relogin.OAuthRefreshToken = "rt-2"
	e3, err := a.clients.Entry(relogin.AccountID, credSig(relogin), relogin.IdentityRevision, relogin.FailureEpoch,
		func(e *codexEntry) (codexsdk.Auth, error) { return a.buildAuth(relogin, e) })
	require.NoError(t, err)
	require.NotSame(t, e1, e3, "重登换 rt ⇒ 必须换代（新 Auth/新轮转状态）")
}

// TestSIWCRotateWritebackReadsExpirySlot 评审坑 #3 的回归锚点：过期时刻是**条目槽**
// （atomic.Pointer），构造期初始化、轮转时由 `WithOnTokenRotatedExpiry` 覆盖、
// rotateWriteback 读槽落库。三件事一起断言：
//   - 构造期槽 = 凭据携带的旧过期时刻；
//   - 轮转后的回写携带**真实**到期时刻（不是构造期旧值，更不是 nil）；
//   - 零值重放不得清空槽（nil 落到端口 = ClearCodexOauthExpiresAt = 探测面立刻判过期）。
func TestSIWCRotateWritebackReadsExpirySlot(t *testing.T) {
	store := &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{Store: store})
	cred := siwcTestCred()
	cred.IdentityRevision = 42

	// 必须经表取条目：rotateWriteback 只对**表内当前条目**落库（isCurrent 守卫），
	// 离线构造的条目会被静默丢弃——那样测的就不是生产的回写路径。
	e, err := a.clients.Entry(cred.AccountID, credSig(cred), cred.IdentityRevision, cred.FailureEpoch,
		func(e *codexEntry) (codexsdk.Auth, error) { return a.buildAuth(cred, e) })
	require.NoError(t, err)
	require.NotNil(t, e.expiresAt.Load(), "构造期必须初始化过期槽")
	require.True(t, e.expiresAt.Load().Equal(*cred.OAuthExpiresAt), "槽初值 = 凭据携带的过期时刻")

	// ① 轮转（SDK 的 expiry 回调）先写槽，再投递 rotated 回调。
	rotated := cred.OAuthExpiresAt.Add(30 * 24 * time.Hour)
	e.storeRotatedExpiry(rotated)
	a.rotateWriteback(e, "siwc-at-new", "rt-1")
	calls := store.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, int64(42), calls[0].sourceRevision, "回写必须带条目当前 K（存储围栏）")
	require.Equal(t, "siwc-at-new", calls[0].at)
	require.Equal(t, "rt-1", calls[0].rt, "缺省刷新令牌 → 保留旧 rt（盲写不落空）")
	require.NotNil(t, calls[0].expiresAt, "回写**绝不**传 nil（nil = 清列 ⇒ 探测面立刻判过期）")
	require.True(t, calls[0].expiresAt.Equal(rotated), "回写必须携带最近一次轮转的真实到期时刻")

	// ② 零值重放（上游未下发 expires_in）：槽保持上次已知值，端口仍收到非 nil。
	e.storeRotatedExpiry(time.Time{})
	a.rotateWriteback(e, "siwc-at-3", "rt-1")
	calls = store.snapshot()
	require.Len(t, calls, 2)
	require.NotNil(t, calls[1].expiresAt)
	require.True(t, calls[1].expiresAt.Equal(rotated), "零值 expiry 不得清空条目槽")
}

// —— 断言小工具 ——

func boolField(t *testing.T, body []byte, key string) bool {
	t.Helper()
	v := gjson.GetBytes(body, key)
	require.True(t, v.Exists(), "请求体必须含 %q：%s", key, string(body))
	return v.Bool()
}

func stringField(t *testing.T, body []byte, key string) string {
	t.Helper()
	v := gjson.GetBytes(body, key)
	require.True(t, v.Exists(), "请求体必须含 %q：%s", key, string(body))
	return v.String()
}

func hasField(body []byte, key string) bool { return gjson.GetBytes(body, key).Exists() }

// headerValue 大小写不敏感地取头值：SDK 的平台面/伪装面直接写 map（键是
// `h["connection"]` / `h["originator"]` 这类小写形式），`Header.Get` 只按规范键
// 查找，会漏掉它们。
func headerValue(h http.Header, name string) string {
	for k, vs := range h {
		if !strings.EqualFold(k, name) || len(vs) == 0 {
			continue
		}
		return vs[0]
	}
	return ""
}

// TestSIWCRotateWritebackRealRefreshOrdering 驱动一次**真实**的 SDK 刷新，把 A14 的
// ②③ 两条从"顺序约定"变成可观测事实：
//
//   - ② expiry 回调先于 rotated：端口收到的 expiry **只可能**来自 expiry 回调
//     （rotateWriteback 自己不知道 `expires_in`），所以「端口拿到了正确值」就是顺序证据；
//   - ③ 端口收到 `expiresAt != nil` 且等于令牌响应的 `expires_in` 换来的时刻。
//
// 刷新请求走 SDK 的 `http.DefaultClient`（`auth_oauth.go:510`，没有可注入的 HTTP
// seam），因此这里按 SDK 自己的测试先例替换 `http.DefaultClient.Transport`——只拦
// 令牌端点，其余请求原样交给 `http.DefaultTransport`。上游 responses 面仍走
// `WithTransport` 注入的假传输，全程零真实网络。
func TestSIWCRotateWritebackRealRefreshOrdering(t *testing.T) {
	const expiresIn = 3600
	tokenURL := "https://auth.openai.com/api/accounts/oauth/token"
	prev := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == tokenURL {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"access_token":"at-new","refresh_token":"rt-1",` +
					`"scope":"openid chatgpt.tokens.use.direct","expires_in":3600}`)),
				Request: req,
			}, nil
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	t.Cleanup(func() { http.DefaultClient.Transport = prev })

	store := &fakeRotationStore{}
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{Store: store})

	// 过期时刻取过去 ⇒ SDK 不预置 at、首个请求前就刷新（这是 SIWC 的 401 自愈路径之一）。
	past := time.Now().Add(-time.Hour)
	cred := siwcTestCred()
	cred.OAuthToken = "at-expired"
	cred.OAuthExpiresAt = &past
	cred.IdentityRevision = 7

	e, err := a.clients.Entry(cred.AccountID, credSig(cred), cred.IdentityRevision, cred.FailureEpoch,
		func(e *codexEntry) (codexsdk.Auth, error) { return a.buildAuth(cred, e) })
	require.NoError(t, err)
	// ① 条目槽构造后 == 凭据携带的旧过期时刻（回写保旧的基线）。
	require.NotNil(t, e.expiresAt.Load())
	require.True(t, e.expiresAt.Load().Equal(past))

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "Bearer at-new", headerValue(req.Header, "Authorization"),
			"刷新出的 at 必须用于本次请求")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n")),
			Request:    req,
		}, nil
	})
	client := codexsdk.NewHTTPClient(e.auth, codexsdk.WithTransport(rt))
	start := time.Now()
	resp, err := client.StreamBody(context.Background(), []byte(`{"model":"gpt-5","input":"hi"}`), codexsdk.Identity{})
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())

	calls := store.snapshot()
	require.Len(t, calls, 1, "一次刷新恰一次回写")
	require.Equal(t, "at-new", calls[0].at)
	require.Equal(t, "rt-1", calls[0].rt, "响应未换 rt ⇒ 保留旧 rt")
	require.Equal(t, int64(7), calls[0].sourceRevision)
	require.NotNil(t, calls[0].expiresAt, "回写绝不传 nil（nil = 清列 ⇒ 探测面立刻判过期）")
	// ③ 值 = 令牌响应的 expires_in 换来的真实时刻（容差覆盖测试自身耗时）。
	want := start.Add(expiresIn * time.Second)
	require.WithinDuration(t, want, *calls[0].expiresAt, 30*time.Second,
		"回写必须携带 expiry 回调给的 expires_in 时刻，而不是构造期旧值")

	// ④ 零值重放：槽保持上一次已知值，端口仍收到非 nil 旧值。
	e.storeRotatedExpiry(time.Time{})
	a.rotateWriteback(e, "at-replay", "rt-1")
	calls = store.snapshot()
	require.Len(t, calls, 2)
	require.NotNil(t, calls[1].expiresAt)
	require.True(t, calls[1].expiresAt.Equal(*calls[0].expiresAt), "零值 expiry 不得清空条目槽")
}
