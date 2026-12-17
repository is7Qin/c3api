// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// spec credential-rotation-propagation §D4 / V15 / V16：`credKey.credentialDigest` 的
// **零值 = 未知维度**（不是"另一个签名"）。
//
// 为什么这一组必须单独存在：摘要只有数据面（随租借冻结）才有值；额度快照
// （`ResolveThrottleDeadline` → `QuotaDeadline`）、健康探测与管理台预览这些**没有租借**
// 的调用面拿到的凭据摘要恒为零值。若把零摘要当成"另一份凭据内容"：
//   - 两个面交替调用 ⇒ 同账号条目反复重建（Auth 单飞/轮转状态/连接池全部作废）；
//   - 更严重的是**吞掉轮转**：数据面条目被零摘要面替换后，旧条目上正在进行的轮转回写
//     被 `isCurrent` 判成陈旧而静默丢弃——DB 停在已被轮换掉的旧 AT 上，其他实例继续用
//     旧 AT 出网（生产 2026-12-17 的 403 长尾）。
//
// 反过来把零摘要当成"同一版内容"也不行：`reportConfigFailure` 的来源门用它判"这份快照
// 是否已被超越"，零摘要条目若把数据面的构造失败判成陈旧，账号就再也等不到失效信号
// （V16 的 fail-closed 方向）。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// zeroDigestSurfaceCred 造一条**零摘要调用面**的凭据：账号行 →
// `CodexCredentialFromAccount` 的投影（额度 resolve / 健康探测 / service 账号用量走的
// 正是这条路），没有 `CredentialDigest`（无租借 ⇒ 无版本事实）。
//
// 与数据面凭据**内容完全相同**（AT/RT/PAT/上游账号逐字一致），差别只在摘要——这正是
// 生产里"同一个账号被两个面同时访问"的形状。
func zeroDigestSurfaceCred(t *testing.T) *domain.AccountCredential {
	t.Helper()
	acct := &domain.Account{
		ID: 7, IdentityRevision: 1,
		Template: &domain.Template{CredentialType: credential.TypeCodexOAuth},
		Ext: &domain.AccountExt{
			AccountID: 7, CredentialType: credential.TypeCodexOAuth,
			CodexIdentity:          &domain.CodexIdentity{InstallationID: "inst-1"},
			CodexAccountID:         strPtr("acc-1"),
			CodexOAuthToken:        strPtr("at-1"),
			CodexOAuthRefreshToken: strPtr("rt-1"),
		},
	}
	cred, ok := CodexCredentialFromAccount(acct)
	require.True(t, ok, "夹具必须是 codex 族账号（模板带 codex 凭据类型）")
	require.Equal(t, [32]byte{}, cred.CredentialDigest, "账号行投影没有摘要（零值 = 未知维度）")
	return &cred
}

// dataPlaneCred 与零摘要面**同一份凭据内容**，额外带上数据面冻结的摘要。
func dataPlaneCred(zero *domain.AccountCredential, digest [32]byte) *domain.AccountCredential {
	c := *zero
	c.CredentialDigest = digest
	return &c
}

// TestZeroDigestSurfaceReusesDataPlaneEntry V15（两向）：
//   - 数据面先建条目 → 零摘要面调用必须**复用**（指针、桶、权威摘要都不变）；
//   - 零摘要先建 → 数据面允许**一次**升级重建，此后两个方向都稳定（不再抖动）。
func TestZeroDigestSurfaceReusesDataPlaneEntry(t *testing.T) {
	t.Run("data_plane_then_zero_digest_surface", func(t *testing.T) {
		a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
		zero := zeroDigestSurfaceCred(t)
		p1, err := a.Prepare(dataPlaneCred(zero, digestRotateOld))
		require.NoError(t, err)
		eg := a.DirectEgress()
		c1, err := a.clientForEntry(p1.entry, eg, domain.CodexResponsesTransportDefault)
		require.NoError(t, err)

		// 额度面（零摘要）调用：条目与它的 client 桶都必须原地复用。
		q, err := a.entryFor(zero)
		require.NoError(t, err)
		require.Same(t, p1.entry, q,
			"零摘要面不得重建数据面条目（否则旧条目的轮转回写会被 isCurrent 丢掉）")
		require.Equal(t, digestRotateOld, q.sig.credentialDigest,
			"复用条目保留**权威**摘要：零值不得覆盖数据面的版本事实")
		require.Same(t, p1.entry, a.clients.Get(7), "表里的当前条目不变")

		c2, err := a.clientForEntry(q, eg, domain.CodexResponsesTransportDefault)
		require.NoError(t, err)
		require.Same(t, c1, c2, "桶随条目复用：零摘要面不得重建连接池")
	})

	t.Run("zero_digest_first_then_one_time_upgrade", func(t *testing.T) {
		a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
		zero := zeroDigestSurfaceCred(t)
		e0, err := a.entryFor(zero)
		require.NoError(t, err)
		require.Equal(t, [32]byte{}, e0.sig.credentialDigest, "零摘要面先建 ⇒ 条目没有版本事实")

		// 数据面带来冻结摘要：允许**一次**升级重建（此后条目自带摘要）。
		p1, err := a.Prepare(dataPlaneCred(zero, digestRotateOld))
		require.NoError(t, err)
		require.NotSame(t, e0, p1.entry, "条目零摘要 + 入参非零 ⇒ 一次升级重建")
		require.Equal(t, digestRotateOld, p1.entry.sig.credentialDigest)

		// 升级之后两个方向都稳定：同一条目、同一摘要，不再来回重建。
		for range 3 {
			q, err := a.entryFor(zero)
			require.NoError(t, err)
			require.Same(t, p1.entry, q, "升级后的零摘要面必须复用（不再与数据面互相重建）")
			require.Equal(t, digestRotateOld, q.sig.credentialDigest)

			p, err := a.Prepare(dataPlaneCred(zero, digestRotateOld))
			require.NoError(t, err)
			require.Same(t, p1.entry, p.entry, "同摘要数据面复用（摘要只在快照重载时变）")
		}
	})
}

// TestRotationWritebackSurvivesZeroDigestSurface V15 的**故障面**：零摘要面调用之后，
// 旧条目上的轮转回写仍必须落库（否则 DB 停在旧 AT 上，正是生产 403 不收敛的形状）。
func TestRotationWritebackSurvivesZeroDigestSurface(t *testing.T) {
	r := newRotationRig(t, nil, []int64{20}, nil)
	// rig 的零摘要凭据先建出条目；数据面随后拿到同一份内容 + 冻结摘要（一次升级重建）。
	zero := oauthCredWithRev(7, "at-old", "rt-old", 1)
	require.Equal(t, [32]byte{}, zero.CredentialDigest)
	data := *zero
	data.CredentialDigest = digestRotateOld
	e, err := r.codex.entryFor(&data)
	require.NoError(t, err)
	require.Same(t, e, r.codex.clients.Get(7))
	require.Equal(t, digestRotateOld, e.sig.credentialDigest)

	// 额度面（零摘要）来回调用：条目不得被替换，否则下面的回写会被来源门丢弃。
	z, err := r.codex.entryFor(zero)
	require.NoError(t, err)
	require.Same(t, e, z, "零摘要面必须复用数据面条目")
	require.True(t, r.codex.clients.isCurrent(e), "旧条目仍是当前条目（轮转回写不会被 isCurrent 吞掉）")

	r.codex.rotateWriteback(e, "at-new", "rt-new")
	calls := r.store.snapshot()
	require.Len(t, calls, 1, "零摘要面调用后旧条目的轮转回写仍必须落库（F1 的核心回归面）")
	require.Equal(t, int64(7), calls[0].accountID)
	require.Equal(t, "at-old", calls[0].expectedAT, "CAS 谓词是**旧** AT")
	require.Equal(t, "at-new", calls[0].at)
	require.Equal(t, "rt-new", calls[0].rt)
	require.Equal(t, [][]int64{{20}}, r.publisher.snapshot(), "轮转成功后照常广播受影响组")
	require.Equal(t, 1, r.invalCalls(), "轮转成功后照常本地失效")
}

// TestZeroDigestSurfaceDoesNotShieldConfigFailure V16：表里存在**零摘要**条目时，
// 数据面的构造失败仍必须走 failure（`supersededBy` 不把零摘要判成"更新的身份"）。
//
// 被 shield 的后果是 fail-open：这条失败是"账号凭据不完整"（oauth 缺 refresh_token）
// 之类必须让账号失效的证据，丢掉它等于让账号永远带病在池里。
func TestZeroDigestSurfaceDoesNotShieldConfigFailure(t *testing.T) {
	failures := &recordingHandler{}
	a := NewCodex(failures.add, testEgressPool(nil), nil, RotationDeps{})
	zero := oauthCredWithRev(7, "at-old", "rt-old", 1)
	e0, err := a.entryFor(zero)
	require.NoError(t, err)
	require.Equal(t, [32]byte{}, e0.sig.credentialDigest)

	// 数据面同一份快照构造失败：来源门必须放行（零摘要不构成"已被超越"的证据）。
	a.reportConfigFailure(dataPlaneCred(zero, digestRotateOld), errCredentialIncomplete)

	calls := failures.snapshot()
	require.Len(t, calls, 1, "零摘要条目不得 shield 数据面的真失败（fail-closed 方向）")
	require.Equal(t, int64(7), calls[0].accountID)
	require.ErrorIs(t, calls[0].fatal, errCredentialIncomplete, "上报的是数据面那条失败本身")
	require.Same(t, e0, a.clients.Get(7), "来源门放行不等于摘条目（invalidateOlder 只看更旧的身份）")
}
