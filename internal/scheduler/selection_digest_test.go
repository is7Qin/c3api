// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

// spec credential-rotation-propagation §N2 / V1–V2：调度器把 OAuth 载荷摘要
// （`payloadDigest`）**随租借冻结**进 selection 包装，供 SDK 侧判"凭据材料换代"。
//
// 两条判据的分工：
//   - V1 钉**冻结**：认领之后快照被替换，凭据投影（内容 + 摘要）仍是认领时那一版
//     ——`Credential()` 绝不能再读 `accountSnapshot.static`（那会让内容与版本分属两代）；
//   - V2 钉**敏感**：同 RT、只换 AT 的重载会让 `staticKey` 不等、`CredentialDigest`
//     不等。改前 SDK 只看 RT，这一档判不出来（AT 换代被旧条目复用）。

// TestSelectionCredentialUsesFrozenPayloadDigest V1：摘要随租借冻结。
func TestSelectionCredentialUsesFrozenPayloadDigest(t *testing.T) {
	s, m, route := oauthRotationFixture(t, "at-old", "rt-old")

	oldLeaf, ok := s.View().Account(1)
	require.True(t, ok)
	oldStatic := oldLeaf.static.Load()
	require.NotNil(t, oldStatic)
	frozen := oldStatic.payload.payloadDigest
	require.NotEqual(t, [32]byte{}, frozen, "夹具必须带非零载荷摘要（否则冻结断言恒真）")

	before := s.View().StaticView().Generation()
	plan := bindStalePlan(t, s, route, "req-frozen-digest")
	pending := bindStalePlan(t, s, route, "req-before-reload")
	sel, _, err := s.ReserveAttempt(&plan)
	require.NoError(t, err)
	t.Cleanup(func() { sel.Handle.Release() })

	cred := sel.Handle.Credential()
	require.Equal(t, frozen, cred.CredentialDigest, "凭据投影的摘要 = 认领时那一版叶的载荷摘要")
	require.Equal(t, "at-old", cred.OAuthToken)

	// 认领之后**强制替换快照叶**（另一实例轮转 → 组重载的同构形态）。
	rotateTokenKNeutral(m, "at-new", "rt-new")
	s.InvalidateAccount(1)
	s.compileOnce()

	curLeaf, ok := s.View().Account(1)
	require.True(t, ok)
	require.NotSame(t, oldLeaf, curLeaf, "载荷换代必须换叶")
	curStatic := curLeaf.static.Load()
	require.NotNil(t, curStatic)
	require.NotEqual(t, frozen, curStatic.payload.payloadDigest, "当前叶的摘要已经变了（否则本用例测不到冻结）")

	// 同 K 轮转不让旧计划过期；新租约必须拿到预留视图而非编译视图的代际。
	s.PublishDecisionForTest(route, &RouteDecision{Primary: ccPrimary(1)})
	current := s.View().StaticView().Generation()
	require.True(t, before != 0 && before < current && current < s.View().Generation())
	fresh, _, err := s.ReserveAttempt(&pending)
	require.NoError(t, err)
	t.Cleanup(fresh.Handle.Release)
	next := fresh.Handle.Credential()
	require.True(t, next.CredentialGeneration == current && next.CredentialDigest == curStatic.payload.payloadDigest)

	after := sel.Handle.Credential()
	require.True(t, cred.CredentialGeneration == before && after.CredentialGeneration == before)
	require.Equal(t, frozen, after.CredentialDigest,
		"摘要随租借冻结：认领之后的快照替换不得改写它（Credential() 不回读 accountSnapshot.static）")
	require.Equal(t, "at-old", after.OAuthToken, "凭据内容同样冻结在认领时那一版（内容与版本必须同代）")
	require.Equal(t, "rt-old", after.OAuthRefreshToken)

	// 分离/零值 handle ⇒ 零值摘要（无租借就没有"这一版凭据"）。
	var nilSel *api.Selection
	require.Equal(t, [32]byte{}, nilSel.HandleOrDetached().Credential().CredentialDigest,
		"分离句柄（nil Selection）⇒ 零值摘要")
	require.Equal(t, [32]byte{}, (&api.Selection{}).HandleOrDetached().Credential().CredentialDigest,
		"零值 Selection 的分离句柄 ⇒ 零值摘要")
}

func TestSelectionResourceGeneration(t *testing.T) {
	standalone, loader, route := oauthRotationFixture(t, "at-old", "rt")
	reserve := func(s *Scheduler) *Selection {
		t.Helper()
		sel, err := s.Select(route.GroupID, domain.FormatOpenAIResponses, route.Model)
		require.NoError(t, err)
		t.Cleanup(sel.Handle.Release)
		return sel
	}
	unmanaged := reserve(standalone)
	require.NotZero(t, unmanaged.Handle.Credential().CredentialGeneration)
	require.Zero(t, unmanaged.Handle.Credential().ResourceGeneration)
	require.Zero(t, (&api.Selection{}).HandleOrDetached().Credential().ResourceGeneration)

	cfg := testCfg()
	table := newRecordingResources(99)
	cfg.ClientResources = table
	cfg.StalenessProbe = &fakeStalenessSource{snap: domain.CompileStaleness{Accounts: 1, Groups: 1, Templates: 1, Memberships: 1, Exts: 1}}
	s := newSchedWithCfg(t, cfg, loader)
	first := table.batch(0)
	old := reserve(s)
	initial := s.View().StaticView().Generation()
	require.NotEqual(t, first.Gen, initial, "初次静态发布换壳时只推进静态代际")
	pending := bindStalePlan(t, s, route, "before-resource-reload")

	// 组更新已签发、路由未发布：旧视图仍旧。静默回收再取号，不得覆盖待发布的版本。
	rotateTokenKNeutral(loader, "at-new", "rt")
	s.InvalidateAccount(1)
	restored := table.batch(1)
	require.Equal(t, first.Gen, reserve(s).Handle.Credential().ResourceGeneration)
	s.backstopTick(t.Context())
	require.Greater(t, table.batch(2).Gen, restored.Gen)
	s.compileOnce()
	published := s.View().StaticView().Generation()
	s.PublishDecisionForTest(route, &RouteDecision{Primary: ccPrimary(1)})
	require.Greater(t, s.View().Generation(), published)
	current, _, err := s.ReserveAttempt(&pending)
	require.NoError(t, err)
	t.Cleanup(current.Handle.Release)

	require.NoError(t, s.InvalidateAllSync())
	s.compileOnce()
	require.Equal(t, table.batch(3).Gen, reserve(s).Handle.Credential().ResourceGeneration)
	require.Equal(t, first.Gen, old.Handle.Credential().ResourceGeneration)
	require.Equal(t, restored.Gen, current.Handle.Credential().ResourceGeneration)
	require.Equal(t, initial, old.Handle.Credential().CredentialGeneration)
	require.Equal(t, published, current.Handle.Credential().CredentialGeneration)
}

// TestCredentialDigestChangesOnATOnlyRotation V2：**同 RT**、只换 AT 的两次重载
// 必须让载荷摘要与 `staticKey` 都变——这是 N2 的动因（改前 SDK 的重建签名只含 RT，
// 这条缝让刷新后的新 AT 被旧条目复用，生产上表现为"DB 已换 AT、实例仍拿旧 AT 出网"）。
func TestCredentialDigestChangesOnATOnlyRotation(t *testing.T) {
	s, m, route := oauthRotationFixture(t, "at-old", "rt-old")

	oldLeaf, ok := s.View().Account(1)
	require.True(t, ok)
	oldStatic := oldLeaf.static.Load()
	require.NotNil(t, oldStatic)
	oldStaticKey := staticKeyOf(oldStatic)
	oldPlanKey := planKeyOf(oldStatic)

	oldPlan := bindStalePlan(t, s, route, "req-at-only-old")
	oldSel, _, err := s.ReserveAttempt(&oldPlan)
	require.NoError(t, err)
	oldCred := oldSel.Handle.Credential()
	oldSel.Handle.Release()
	require.Equal(t, oldStatic.payload.payloadDigest, oldCred.CredentialDigest)

	// **RT 不变、只换 AT**（上游不下发新 RT 的真实形态）。
	rotateTokenKNeutral(m, "at-new", "rt-old")
	s.InvalidateAccount(1)
	s.compileOnce()

	curLeaf, ok := s.View().Account(1)
	require.True(t, ok)
	require.NotSame(t, oldLeaf, curLeaf, "AT 换代必须换叶：staticKey 不等")
	curStatic := curLeaf.static.Load()
	require.NotNil(t, curStatic)
	require.NotEqual(t, oldStaticKey, staticKeyOf(curStatic),
		"staticKey 必须不等（载荷摘要入键）：同 RT 的 AT 换代是最容易漏检的一档")
	require.Equal(t, oldStatic.acc.IdentityRevision, curStatic.acc.IdentityRevision,
		"SDK 自刷新是 K 中性：AT 换代不得推进身份代际")
	require.Equal(t, oldPlanKey, planKeyOf(curStatic),
		"计划键不变：AT 只影响载荷新鲜度，不影响计划有效性（两件事不共用一个比较）")

	newPlan := bindStalePlan(t, s, route, "req-at-only-new")
	newSel, _, err := s.ReserveAttempt(&newPlan)
	require.NoError(t, err)
	t.Cleanup(func() { newSel.Handle.Release() })
	newCred := newSel.Handle.Credential()
	require.NotEqual(t, oldCred.CredentialDigest, newCred.CredentialDigest,
		"CredentialDigest 必须随 AT 换代而变（SDK 重建签名据此换条目）")
	require.Equal(t, "at-new", newCred.OAuthToken)
	require.Equal(t, "rt-old", newCred.OAuthRefreshToken, "夹具刻意保持同 RT：差异只能来自 AT")
	require.NotEqual(t, [32]byte{}, newCred.CredentialDigest, "新摘要不得退化成零值")

	// 零摘要只属于"没有租借"的调用面：数据面凭据必须带摘要（否则换代判据失效）。
	require.NotEqual(t, [32]byte{}, oldCred.CredentialDigest)
	require.NotEqual(t, domain.AccountCredential{}.CredentialDigest, oldCred.CredentialDigest)
}
