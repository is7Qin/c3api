// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// spec credential-rotation-propagation §N4/§N5、V7：刷新终态的**每条目一次**陈旧
// 凭据裁决。
//
// 场景（多实例并发刷新）：另一个实例已经用同一 RT 轮转成功并把 DB 写成新 AT/RT；
// 本实例拿到 `invalid_grant`（SDK 归成 RefreshOAuthError 判死类）。不裁决就会把
// 可用账号判死——production 2026-12-17 的成因之一。
//
// 判据矩阵（每档一条子用例）：
//
//	DB 的 K/AT/RT 任一异于本地 ⇒ 采纳（不判死、不消耗 reported、evict+inval）
//	三者全同               ⇒ 走现有判死链（failure 调用一次）
//	读失败 / 条目缺失       ⇒ fail-closed 走判死链（并留 credential_verdict_unavailable）
//	reader 未装配（nil）    ⇒ 不触碰裁决位，旧行为
//	裁决位 1/2/3            ⇒ 直接丢弃（不读 DB、不上报）

import (
	"context"
	"errors"
	"sync"
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// fakeCredentialReader 记录 DB 凭据读面调用次数（每条目最多一次是硬要求）。
type fakeCredentialReader struct {
	mu    sync.Mutex
	cred  *domain.AccountCredential
	err   error
	calls int
}

func (f *fakeCredentialReader) read(ctx context.Context, accountID int64) (*domain.AccountCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.cred, nil
}

func (f *fakeCredentialReader) callsN() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// verdictRig 裁决面的测试装配。
type verdictRig struct {
	codex    *Codex
	reader   *fakeCredentialReader
	failures *recordingHandler
	invals   int
	mu       sync.Mutex
	logPath  string
	entry    *codexEntry
}

func newVerdictRig(t *testing.T, reader *fakeCredentialReader) *verdictRig {
	t.Helper()
	r := &verdictRig{reader: reader, failures: &recordingHandler{}}
	log, logPath := newEpochTestLogger(t)
	r.logPath = logPath
	deps := RotationDeps{
		Store:              &fakeRotationStore{},
		InvalidateSnapshot: func(int64) { r.mu.Lock(); r.invals++; r.mu.Unlock() },
		Log:                log,
	}
	if reader != nil {
		deps.ReadPersistedCredential = reader.read
	}
	r.codex = NewCodex(r.failures.add, testEgressPool(nil), nil, deps)
	e, err := r.codex.entryFor(oauthCredWithRev(7, "at-old", "rt-old", 1))
	require.NoError(t, err)
	r.entry = e
	return r
}

func (r *verdictRig) invalCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.invals
}

// refreshFatal 一次"刷新被拒"终态（SDK 分类后的类型，errors.As 可命中）。
func refreshFatal() error { return &codexsdk.RefreshOAuthError{Code: "invalid_grant"} }

// report 走生产入口（reportCredentialEvent），evict=false（与 FatalPrepared 的帧
// 路径同参数；判死链自身的 evict 语义另行覆盖）。
func (r *verdictRig) report(fatal error) {
	e := r.entry
	r.codex.reportCredentialEvent(e, e.srcRev.Load(), e.failureEpoch.Load(), fatal, true)
}

// TestFatalVerdictAdoptsSupersededCredential V7 主判据：DB 三值任一异于本地 ⇒
// 采纳 DB 凭据（不判死、evict + 本地失效）。
func TestFatalVerdictAdoptsSupersededCredential(t *testing.T) {
	supersededBy := map[string]*domain.AccountCredential{
		"at_differs": {AccountID: 7, IdentityRevision: 1, FailureEpoch: 1,
			OAuthToken: "at-new", OAuthRefreshToken: "rt-old"},
		"rt_differs": {AccountID: 7, IdentityRevision: 1, FailureEpoch: 1,
			OAuthToken: "at-old", OAuthRefreshToken: "rt-new"},
		"k_differs": {AccountID: 7, IdentityRevision: 2, FailureEpoch: 1,
			OAuthToken: "at-old", OAuthRefreshToken: "rt-old"},
	}
	for name, dbCred := range supersededBy {
		t.Run(name, func(t *testing.T) {
			reader := &fakeCredentialReader{cred: dbCred}
			r := newVerdictRig(t, reader)

			r.report(refreshFatal())

			require.Equal(t, 1, reader.callsN(), "每条目恰一次 DB 读")
			require.Empty(t, r.failures.snapshot(),
				"DB 已换代 ⇒ 不得判死（那正是另一实例轮转成功后的假 invalid_grant）")
			require.Nil(t, r.codex.clients.Get(7), "本地过期条目被摘除（下一次请求按 DB 重建）")
			require.Equal(t, 1, r.invalCalls(), "本地失效快照 ⇒ 采纳 DB 真值")
			require.Equal(t, credentialVerdictSuperseded, r.entry.rotationVerdict.Load())
			requireDroppedWarn(t, r.logPath, 7, 1, 1, "credential_superseded")
		})
	}
}

// TestFatalVerdictTerminalKeepsDeathChain 三值全同 ⇒ 入 3，走现有判死链（一次上报）。
func TestFatalVerdictTerminalKeepsDeathChain(t *testing.T) {
	reader := &fakeCredentialReader{cred: &domain.AccountCredential{
		AccountID: 7, IdentityRevision: 1, FailureEpoch: 1,
		OAuthToken: "at-old", OAuthRefreshToken: "rt-old",
	}}
	r := newVerdictRig(t, reader)

	r.report(refreshFatal())

	require.Equal(t, 1, reader.callsN())
	calls := r.failures.snapshot()
	require.Len(t, calls, 1, "DB 与本地一致 ⇒ 按现有判死链上报一次")
	require.Equal(t, int64(7), calls[0].accountID)
	require.Equal(t, int64(1), calls[0].sourceRevision, "上报携带**来源** K（不是回读的当前值）")
	require.Equal(t, credentialVerdictTerminal, r.entry.rotationVerdict.Load())
	require.Zero(t, r.invalCalls(), "真终止不走采纳路径")
	require.Empty(t, droppedWarns(t, r.logPath), "终止不是丢弃，不得留丢弃 Warn")
}

// TestFatalVerdictReadFailureFailsClosed 读失败/缺失 ⇒ 置 3 + Warn + 继续判死链
// （不因读故障放过真死账号）。
func TestFatalVerdictReadFailureFailsClosed(t *testing.T) {
	cases := map[string]*fakeCredentialReader{
		"read_error": {err: errors.New("db down")},
		"missing":    {cred: nil},
	}
	for name, reader := range cases {
		t.Run(name, func(t *testing.T) {
			r := newVerdictRig(t, reader)

			r.report(refreshFatal())

			require.Equal(t, 1, reader.callsN())
			require.Len(t, r.failures.snapshot(), 1, "读不到 DB ⇒ fail-closed：照旧判死")
			require.Equal(t, credentialVerdictTerminal, r.entry.rotationVerdict.Load())
			requireDroppedWarn(t, r.logPath, 7, 1, 1, "credential_verdict_unavailable")
		})
	}
}

// TestFatalVerdictUnwiredKeepsLegacyBehavior reader 未装配 ⇒ 不触碰裁决位，旧行为。
func TestFatalVerdictUnwiredKeepsLegacyBehavior(t *testing.T) {
	r := newVerdictRig(t, nil)

	r.report(refreshFatal())

	require.Len(t, r.failures.snapshot(), 1, "未装配采纳面 ⇒ 保持改动前的判死行为")
	require.Equal(t, credentialVerdictUnknown, r.entry.rotationVerdict.Load(),
		"未装配时不得触碰裁决位（0 才允许后续装配/其它事件继续判）")
	require.Empty(t, droppedWarns(t, r.logPath))
}

// TestFatalVerdictSecondFatalDropped 同一条目的第二次 fatal：不重复读 DB、
// 不再次判死（裁决位已在 2/3）。
func TestFatalVerdictSecondFatalDropped(t *testing.T) {
	t.Run("after_terminal", func(t *testing.T) {
		reader := &fakeCredentialReader{cred: &domain.AccountCredential{
			AccountID: 7, IdentityRevision: 1, FailureEpoch: 1,
			OAuthToken: "at-old", OAuthRefreshToken: "rt-old",
		}}
		r := newVerdictRig(t, reader)

		r.report(refreshFatal())
		r.report(refreshFatal())

		require.Equal(t, 1, reader.callsN(), "第二次 fatal 不得再读 DB")
		require.Len(t, r.failures.snapshot(), 1, "第二次 fatal 不得再次上报")
	})

	t.Run("after_superseded", func(t *testing.T) {
		reader := &fakeCredentialReader{cred: &domain.AccountCredential{
			AccountID: 7, IdentityRevision: 1, FailureEpoch: 1,
			OAuthToken: "at-new", OAuthRefreshToken: "rt-new",
		}}
		r := newVerdictRig(t, reader)

		r.report(refreshFatal())
		r.report(refreshFatal()) // 条目已被摘除；第二次进来仍需被裁决位挡住

		require.Equal(t, 1, reader.callsN(), "采纳之后不得重复读 DB")
		require.Empty(t, r.failures.snapshot())
	})
}

// TestFatalVerdictCheckingStateDropsEvent 见到 1（别人正在判）⇒ 直接丢弃：不读 DB、
// 不上报。这条同时钉住"state=1 不是永久态"的对偶面——1 的 owner 一定会推进到 2/3。
func TestFatalVerdictCheckingStateDropsEvent(t *testing.T) {
	reader := &fakeCredentialReader{cred: &domain.AccountCredential{AccountID: 7, IdentityRevision: 9}}
	r := newVerdictRig(t, reader)
	r.entry.rotationVerdict.Store(credentialVerdictChecking)

	r.report(refreshFatal())

	require.Zero(t, reader.callsN(), "非 owner 不读 DB")
	require.Empty(t, r.failures.snapshot(), "非 owner 不上报")
	require.Equal(t, credentialVerdictChecking, r.entry.rotationVerdict.Load(),
		"非 owner 不得改写裁决位（否则会把 owner 的 DB 读结果覆盖掉）")
}

// TestFatalVerdictIgnoresNonRefreshTerminals 只有刷新/鉴权终态类错误才裁决：
// 其它 fatal（如账号禁用）不触发 DB 读，裁决位保持 0。
func TestFatalVerdictIgnoresNonRefreshTerminals(t *testing.T) {
	reader := &fakeCredentialReader{cred: &domain.AccountCredential{AccountID: 7, IdentityRevision: 9}}
	r := newVerdictRig(t, reader)

	r.report(&codexsdk.AccountDisabledError{StatusCode: 403, Detail: "account deactivated"})

	require.Zero(t, reader.callsN(), "非刷新终态不做裁决（避免无关 fatal 付一次 DB 读）")
	require.Equal(t, credentialVerdictUnknown, r.entry.rotationVerdict.Load())
	require.Len(t, r.failures.snapshot(), 1, "照旧走判死链")
}

// TestFatalVerdictSupersededThenRebuild 采纳之后的新条目：从 DB 新凭据重建，
// 旋转材料是新 AT/RT，裁决位重新归零（下一版凭据重新拥有一次裁决机会）。
func TestFatalVerdictSupersededThenRebuild(t *testing.T) {
	dbCred := &domain.AccountCredential{
		AccountID: 7, IdentityRevision: 1, FailureEpoch: 1,
		OAuthToken: "at-new", OAuthRefreshToken: "rt-new", CredentialDigest: digestRotateNew,
	}
	reader := &fakeCredentialReader{cred: dbCred}
	r := newVerdictRig(t, reader)

	r.report(refreshFatal())
	require.Nil(t, r.codex.clients.Get(7))

	// 快照重载（组重载）后下一条请求拿到的就是 DB 那一版凭据。
	rebuilt, err := r.codex.Prepare(dbCred)
	require.NoError(t, err)
	require.NotSame(t, r.entry, rebuilt.entry, "采纳后重建出**新**条目")
	require.Same(t, rebuilt.entry, r.codex.clients.Get(7))
	require.Equal(t, credentialVerdictUnknown, rebuilt.entry.rotationVerdict.Load(),
		"新条目重新拥有一次裁决机会（旧条目的 2 不得继承）")
	at, rt := rebuilt.entry.rotationTokens()
	require.Equal(t, "at-new", at)
	require.Equal(t, "rt-new", rt)
}
