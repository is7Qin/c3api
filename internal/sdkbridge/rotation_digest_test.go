// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// spec credential-rotation-propagation §N2 / V2（SDK 侧的判据）：重建签名必须吸收
// **随租借冻结的载荷摘要**（`domain.AccountCredential.CredentialDigest`）。
//
// 为什么这一条必须单独测：`credKey` 里新增的是 digest，不是 AT 明文。只断言
// "摘要变了" 或 "credSig 字段不同" 都抓不到真正的缺陷——真正要证明的是
// **ClientTable 换了条目**（连接池、Auth、旋转材料全随条目走）。改前 RT 不变时
// 条目被复用，旧 Auth 继续用内存里的旧 AT 出网（生产 2026-12-17 的 403 长尾）。

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// digestFixture 两枚互不相同的载荷摘要（真实摘要是 sha256，测试只需要"不等"）。
var (
	digestRotateOld = [32]byte{0xA1}
	digestRotateNew = [32]byte{0xB2}
)

// TestATOnlyRotationRebuildsCodexEntry V2：**同 RT**、只换 AT + 摘要 ⇒
// 重建签名不等 ⇒ 条目与 client 桶都换新。
func TestATOnlyRotationRebuildsCodexEntry(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	base := &domain.AccountCredential{
		AccountID: 7, InstallationID: "inst-1", CodexAccountID: "acc-1",
		OAuthToken: "at-1", OAuthRefreshToken: "rt-1", CredentialDigest: digestRotateOld,
	}
	p1, err := a.Prepare(base)
	require.NoError(t, err)

	// 快照重载读回的下一版：RT 逐字不变，只有 AT 与摘要换代。
	rotated := *base
	rotated.OAuthToken = "at-2"
	rotated.CredentialDigest = digestRotateNew
	require.NotEqual(t, credSig(base), credSig(&rotated),
		"同 RT 不同 AT：重建签名必须不等（摘要入键）")

	p2, err := a.Prepare(&rotated)
	require.NoError(t, err)
	require.NotSame(t, p1.entry, p2.entry,
		"AT 换代必须换**条目**（不是只换字段）：旧 Auth 的 at 缓存会让实例继续用旧 AT 出网")
	require.Same(t, p2.entry, a.clients.Get(7), "新条目成为当前版本")
	require.Equal(t, p1.Owner(), p2.Owner(), "owner 不含 AT/RT：会话 ts 不清（同一条上游对话）")

	eg := a.DirectEgress()
	c1, err := a.clientForEntry(p1.entry, eg, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	c2, err := a.clientForEntry(p2.entry, eg, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.NotSame(t, c1, c2,
		"ClientTable 换条目 ⇒ 换 client（桶挂在条目上）：只断言字段不同会漏掉'/旧连接池继续载旧 auth/'")

	at, rt := p2.entry.rotationTokens()
	require.Equal(t, "at-2", at, "新条目的轮转材料来自新凭据（DB 新 AT）")
	require.Equal(t, "rt-1", rt, "同 RT 场景下材料也必须整体换代")

	// 同一版凭据再来一次：仍复用（摘要没变就不得重建，否则又变成每请求重建）。
	p3, err := a.Prepare(&rotated)
	require.NoError(t, err)
	require.Same(t, p2.entry, p3.entry, "同摘要 ⇒ 复用条目（摘要只在快照重载时变）")
}

// TestATOnlyRotationWithoutDigestKeepsEntry 零摘要调用面（无 Selection：同步额度
// 快照、健康探测、测试直连）之间 AT 换代**不**重建条目：零摘要 = **未知维度**
// （spec credential-rotation-propagation §D4），不是"另一个签名"。
//
// 责任划分：摘要必须由调度器随租借填充；没有租借就没有"这份材料属于哪一版"的事实，
// 于是两个零摘要调用之间只能按 RT/PAT/上游账号判重建。**跨面**语义（数据面 ↔ 零摘要
// 面）见 zero_digest_surface_test.go：条目非零 + 入参零 ⇒ 复用；条目零 + 入参非零 ⇒
// 允许一次升级重建。
func TestATOnlyRotationWithoutDigestKeepsEntry(t *testing.T) {
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	base := &domain.AccountCredential{AccountID: 7, OAuthToken: "at-1", OAuthRefreshToken: "rt-1"}
	p1, err := a.Prepare(base)
	require.NoError(t, err)

	rotated := *base
	rotated.OAuthToken = "at-2"
	p2, err := a.Prepare(&rotated)
	require.NoError(t, err)
	require.Same(t, p1.entry, p2.entry, "零摘要调用面不参与换代判定（无租借 ⇒ 无版本事实）")
	require.Equal(t, "at-1", func() string { at, _ := p1.entry.rotationTokens(); return at }(),
		"复用语义下条目材料仍是构造时那一版（与改动前一致）")
}
