// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"testing"

	"github.com/stretchr/testify/require"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// mustPrepare 取测试用例的准备句柄。夹具凭据恒可准备，`Prepare` 报错就是夹具坏了
// （被忽略的那种错误会在下游退化成 errUnprepared，离真正的原因很远），所以就地判红。
//
// 存在的理由不只是省几行：显式 `Prepare` 再调 `*Prepared` 是本包**唯一**的调用形状
// （未 Prepared 的 `Responses/StreamBody/Dial` 已删除），测试必须和生产走同一道门。
func mustPrepare(t *testing.T, a *Codex, cred *domain.AccountCredential) Prepared {
	t.Helper()
	p, err := a.Prepare(cred)
	require.NoError(t, err, "Prepare 夹具凭据")
	return p
}

// TestPreparedOwnerComesFromEntry owner 从**准备好的条目句柄**读，不对请求里的凭据
// 快照重新散列：同一句柄 ⟺ 同一 owner/auth，但只有当前条目可复用 client。
//
// 结构保证：owner 的字段（上游账号/PAT）是 credKey 的子集 ⇒ 任何 owner 维度变化都
// 会重建条目，冻结在条目上的 owner 恒与当前凭据版本一致，不存在"新 owner + 旧 auth"
// 的分叉。installation 不在这两套判据里（会话身份配置，由会话/线程版本承担）。
//
// 随后一次真正的凭据替换（PAT 变）才重建条目：新句柄的 owner/client 与旧句柄不同，
// 而旧句柄（在飞请求）继续保持自己的版本。
func TestPreparedOwnerComesFromEntry(t *testing.T) {
	up, capture := newCodexRespUpstream(t, codexRespStep{status: 200, events: []string{t6RespCreated, t6RespDone}})
	a := NewCodex(nil, testEgressPool(newOfficialRewriteTransport(t, up.URL)), nil, RotationDeps{})
	eg := a.DirectEgress()
	oldCred := &domain.AccountCredential{AccountID: 7, InstallationID: "install-1", PATKey: "pat-old"}

	oldPrep, err := a.Prepare(oldCred)
	require.NoError(t, err)
	require.Equal(t, CredOwner(oldCred), oldPrep.Owner(), "条目刚建：owner = 构造它的那版凭据")
	oldClient, err := a.clientForEntry(oldPrep, eg, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)

	// installation 变（既不在 credKey 也不在 owner ⇒ 条目与 owner 都复用）：ts 清空
	// 由会话重建承担（新线程、ts 自然为空），不靠改 owner。
	reinstalled := *oldCred
	reinstalled.InstallationID = "install-2"
	samePrep, err := a.Prepare(&reinstalled)
	require.NoError(t, err)
	require.Same(t, oldPrep.entry, samePrep.entry, "installation 不在重建判据里 ⇒ 同一条目")
	require.Equal(t, oldPrep.Owner(), samePrep.Owner(), "owner 只认条目的凭据版本")
	require.Equal(t, CredOwner(&reinstalled), samePrep.Owner(),
		"owner 字段是 credKey 子集 ⇒ 快照与条目恒同版")

	// 真正的凭据替换（PAT 变）⇒ 条目重建，owner/client 换版。
	newCred := *oldCred
	newCred.PATKey = "pat-new"
	newPrep, err := a.Prepare(&newCred)
	require.NoError(t, err)
	require.NotSame(t, oldPrep.entry, newPrep.entry, "PAT 变 ⇒ 条目重建")
	require.NotEqual(t, oldPrep.Owner(), newPrep.Owner())
	require.Same(t, newPrep.entry, a.clients.Get(7))

	newClient, err := a.clientForEntry(newPrep, eg, domain.CodexResponsesTransportDefault)
	require.NoError(t, err)
	require.NotSame(t, oldClient, newClient, "不同凭据版本的请求不得复用同一 client 桶")

	// 旧句柄只能一次性排空。实际请求仍带旧 PAT，既不借新桶也不在死条目上回灌。
	previous := oldClient
	for i := range 2 {
		staleClient, err := a.clientForEntry(oldPrep, eg, domain.CodexResponsesTransportDefault)
		require.NoError(t, err)
		require.NotSame(t, newClient, staleClient, "旧句柄不得拿到新 auth 的 client")
		require.NotSame(t, previous, staleClient, "旧句柄不得复用 client")
		resp, err := staleClient.StreamBody(t.Context(), []byte(`{"model":"gpt-5.6","input":"hi"}`), codexsdk.Identity{})
		require.NoError(t, err)
		require.Contains(t, readAndCloseBody(t, resp.Body), "response.completed")
		require.Equal(t, i+1, capture.callsN())
		require.True(t, capture.auth(i) == "Bearer pat-old", "旧句柄实际出网必须使用旧 PAT")
		require.Equal(t, CredOwner(oldCred), oldPrep.Owner(), "旧句柄的 owner 不随后续 Prepare 变化")
		require.Empty(t, testEntryBuckets(a, oldPrep.entry))
		previous = staleClient
	}
	require.Same(t, newClient, testCachedClient(a, a.clients.Get(7), clientKey{}),
		"活条目的直连桶是**新** auth 的 client")
	require.NotSame(t, oldClient, testCachedClient(a, a.clients.Get(7), clientKey{}),
		"旧 auth 的 client 不得留在活条目的桶里")
}
