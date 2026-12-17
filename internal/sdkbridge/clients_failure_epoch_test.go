// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// clients_failure_epoch_test.go 是 B2 的验收（spec §9 V11）：**同签名条目复用**时
// 判决代际 E 必须与来源身份代际 K 一样**单调抬升**，且凭据自身的证据（Auth 判死
// 回调）读到的是**条目当前** E。
//
// 为什么这是必须的：recover 只推进 `failure_epoch`，凭据内容（rt/PAT/上游账号）
// 完全不变 ⇒ 条目按签名复用、Auth 不重建。若复用不抬 E，条目会永远带着 recover
// 之前的 E，Auth 回调级判决全被 `FailAccountCAS` 的 E guard 拒掉——该失效的账号
// 永远失效不了（fail-closed 方向的漏洞，比误判更难发现）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestClientTableRaisesFailureEpochOnReuse 判"复用抬 E + Auth 回调读新值 + 请求级证据冻结"：
//
//	① 条目表面：同签名 Entry 两次，第二次 E 更大 ⇒ 同一条目、E 抬到新值、不重建 Auth；
//	   更旧的 E 快照不得把观测值回退（与 K 同纪律）。
//	② 适配层面：Auth 判死回调（SDK 的 `WithPATOnAuthFatal`）把**条目当前** E 上报，
//	   而不是构造条目时那一版 E。
//	③ 请求级证据（`request_level_evidence_stays_frozen`）：条目被抬高之后，一次
//	   请求句柄产生的 fatal 仍带**准备时冻结**的 E——两条读法方向相反，缺一条就会
//	   把"条目当前值"与"请求自己的事实"混成一套（spec §6 B2 / §11 R3 的分界）。
func TestClientTableRaisesFailureEpochOnReuse(t *testing.T) {
	t.Run("entry_reuse_raises_epoch_monotonically", func(t *testing.T) {
		table := NewClientTable()
		cred := &domain.AccountCredential{AccountID: 9, PATKey: "pat-epoch", IdentityRevision: 3, FailureEpoch: 1}
		builds := 0
		build := func(*codexEntry) (codexsdk.Auth, error) {
			builds++
			return codexsdk.PAT(cred.PATKey), nil
		}

		e1, err := table.Entry(cred.AccountID, credSig(cred), cred.IdentityRevision, cred.FailureEpoch, build)
		require.NoError(t, err)
		require.Equal(t, int64(1), e1.failureEpoch.Load(), "新条目按快照初始化 E")
		require.Equal(t, 1, builds)

		// recover 推进 E，凭据内容不变（同签名）⇒ 复用同一条目并单调抬升 E。
		e2, err := table.Entry(cred.AccountID, credSig(cred), cred.IdentityRevision, 2, build)
		require.NoError(t, err)
		require.Same(t, e1, e2, "同签名复用同一条目（Auth 不重建）")
		require.Equal(t, int64(2), e2.failureEpoch.Load(), "复用必须抬 E")
		require.Equal(t, 1, builds, "抬 E 不是重建")

		// 更旧的 E 快照（迟到请求/旧出口）不得把条目上的观测值回退。
		e3, err := table.Entry(cred.AccountID, credSig(cred), cred.IdentityRevision, 1, build)
		require.NoError(t, err)
		require.Same(t, e1, e3)
		require.Equal(t, int64(2), e3.failureEpoch.Load(), "E 单调：小 E 快照不得回退")

		// K 与 E 同一纪律：更大的 K 也仍然抬升（不重建）。
		e4, err := table.Entry(cred.AccountID, credSig(cred), 4, 3, build)
		require.NoError(t, err)
		require.Same(t, e1, e4)
		require.Equal(t, int64(4), e4.srcRev.Load(), "K 单调抬升")
		require.Equal(t, int64(3), e4.failureEpoch.Load(), "K/E 同一次复用都抬升")
		require.Equal(t, 1, builds, "K/E 抬升都不重建 Auth")
	})

	t.Run("auth_callback_reads_current_entry_epoch", func(t *testing.T) {
		// PAT 判死：401 + `token_revoked` ⇒ SDK 分类为 fatal，触发 `WithPATOnAuthFatal`
		// （与 `TestCodexUsageSnapshotFatalEntryLifecycle` 同一条真实路径）。
		srv, _ := newUsageUpstream(t, codexUpstreamStep{status: 401, body: `{"error":{"code":"token_revoked"}}`})

		var mu sync.Mutex
		var got []CredentialFailure
		recorder := func(ev CredentialFailure) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, ev)
		}
		a := NewCodex(recorder, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})

		cred := &domain.AccountCredential{
			AccountID: 11, PATKey: "pat-epoch-cb", IdentityRevision: 3, FailureEpoch: 1,
			OAuthExpiresAt: new(time.Now().Add(time.Hour)),
		}
		e, err := a.entryFor(cred)
		require.NoError(t, err)
		require.Equal(t, int64(1), e.failureEpoch.Load())

		// recover 之后：同签名快照（同 rt/PAT/账号）带着新 E 回来 ⇒ 复用并抬 E。
		bumped := *cred
		bumped.FailureEpoch = 2
		eBumped, err := a.entryFor(&bumped)
		require.NoError(t, err)
		require.Same(t, e, eBumped, "同签名凭据复用同一条目")
		require.Equal(t, int64(2), eBumped.failureEpoch.Load(), "复用抬 E")

		// 凭据自身的证据（Auth 判死回调）读**条目当前** E = 2（不是构造期的 1）。
		_, err = a.GetUsageSnapshot(context.Background(), &bumped)
		require.ErrorIs(t, err, ErrAuthExpired, "致命 401 经 SDK 判死走统一 fatal 判定")

		mu.Lock()
		events := append([]CredentialFailure(nil), got...)
		mu.Unlock()
		require.Len(t, events, 1, "双源去重后单次上报")
		require.Equal(t, int64(11), events[0].AccountID)
		require.Equal(t, int64(3), events[0].SourceRevision, "Auth 回调读条目当前 K")
		require.Equal(t, int64(2), events[0].SourceFailureEpoch,
			"Auth 回调读条目**当前** E（复用抬升后的值），不是构造期冻结点")
	})

	// ③ 请求级证据**不随条目回读**（spec §9 V11 ③）：`Prepare` 冻结 E=1，之后同签名
	// 复用把条目 E 抬到 2；这条请求自己的 fatal 上报必须仍是 **E=1**。
	//
	// 为什么这条钉必须存在（B2 的第二个方向）：条目当前值那条读法（②）是给**凭据
	// 自身的证据**用的——它说的是"这条活条目此刻被授权的那一代"（R3 已裁决接受
	// "recover 之前的 Auth 观测带着新 E 落库"）。请求级证据说的却是另一件事：
	// "**这一次请求**观测到的判决，是在哪一代判决环境里产生的"。二者共用一个字段名
	// 但方向相反；若请求路径顺手回读条目当前值，recover 之后到达的在飞判决就会被
	// 升格成新代际的事实——正是 `FailAccountCAS` 的 E guard 存在的理由（围栏会放行
	// 本该被拒的旧判决）。变异自测：把 `codex.go` 的 `translateDialError`（请求级
	// 调用点）里的 `p.failureEpoch` 改成 `e.failureEpoch.Load()` ⇒ 本条红（观测值
	// 立刻变成下面断言的 2）；三条调用点的覆盖由源码门
	// `TestCodexPreparedRequestLevelEpochStaysFrozen` 负责。
	//
	// 为什么本子用例直接调翻译层、而**升级响应**判死那条改用真实 Dial（见 ④）：
	// 这里用的是**刷新派生**的 fatal（`*AuthPermanentlyRevokedError`），SDK 在把它交回
	// 调用方之前会先触发 Auth 判死回调（`refreshWithRetry` → `setFatal`），而回调按设计
	// 读条目**当前** E 并独占同一条 `reported` CAS ⇒ 真实 Dial 上这条路径的唯一上报者
	// 是回调，冻结 E 不可观测（R3 的既有口径）。因此本子用例只在"请求级翻译是唯一
	// 上报者"这一面观测冻结语义——它也正是被 `Prepared` 保护的调用点，
	// `translateDialError` 里那行 `p.failureEpoch` 就是唯一的读点。
	t.Run("request_level_evidence_stays_frozen", func(t *testing.T) {
		var mu sync.Mutex
		var got []CredentialFailure
		recorder := func(ev CredentialFailure) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, ev)
		}
		// 无出口池/无网络：本用例只走"请求句柄 → 请求级 fatal 翻译"这一段（真正的
		// 鉴别面），不发任何上游流量。
		a := NewCodex(recorder, nil, nil, RotationDeps{})

		cred := &domain.AccountCredential{AccountID: 21, PATKey: "pat-frozen", IdentityRevision: 3, FailureEpoch: 1}
		p := mustPrepare(t, a, cred)
		require.Equal(t, int64(1), p.failureEpoch, "Prepare 冻结来源 E")
		require.Equal(t, int64(3), p.srcRev, "Prepare 冻结来源 K")
		require.Equal(t, int64(1), p.entry.failureEpoch.Load())

		// recover：凭据内容不变（同签名）⇒ 复用同一条目并把 E 抬到 2。
		bumped := *cred
		bumped.FailureEpoch = 2
		eBumped, err := a.entryFor(&bumped)
		require.NoError(t, err)
		require.Same(t, p.entry, eBumped, "同签名复用同一条目")
		require.Equal(t, int64(2), p.entry.failureEpoch.Load(),
			"条目当前 E 已是 2 —— 请求级证据若回读它就会变成 2（本用例的鉴别前提）")

		// 请求级 fatal：`translateDialError` 是 `Prepared` 句柄（冻结 K/E）的翻译面
		// （非 `*DialError` 的 fatal 走 translateError → reportCredentialEvent）。
		//
		// 为什么直接调这一层而不是驱动一条真实 Dial：本用例喂的是**刷新派生**的 fatal，
		// SDK 在把它交回调用方之前**已经**先触发 Auth 判死回调（`refreshWithRetry` →
		// `setFatal`），回调按设计读条目当前 E 并独占 `reported` CAS ⇒ 真实 Dial 上这条
		// 路径能观测到的永远是条目当前值（R3），冻结 E 不可观测。**升级响应**判死则是
		// 另一条面（不经 Auth 回调），冻结 E 在真实 Dial 上可观测——见 ④。
		fatal := &codexsdk.AuthPermanentlyRevokedError{Code: "token_invalidated"}
		err = a.translateDialError(p.entry, p, fatal)
		require.Error(t, err)
		require.True(t, IsFatal(err), "判死类型原样透传（fatal 集）")

		mu.Lock()
		events := append([]CredentialFailure(nil), got...)
		mu.Unlock()
		require.Len(t, events, 1, "请求级 fatal 单次上报")
		require.Equal(t, int64(21), events[0].AccountID)
		require.Equal(t, int64(3), events[0].SourceRevision, "请求级证据用冻结的 K")
		require.Equal(t, int64(1), events[0].SourceFailureEpoch,
			"请求级证据用**冻结**的 E（Prepare 时的 1），绝不回读条目当前值（此刻是 2）")
	})

	// ④ 真实 Dial 上的冻结 E（spec §9 V11 ④）：**升级响应**判死走
	// `dialUpgradeError → upstreamTerminalVerdict`（SDK 唯一判死入口），这条面**不**
	// 触发 Auth 回调（回调只挂在 refresh / 业务错误帧那几条面上）⇒ 请求级翻译
	// （`translateDialError`）是唯一上报者，冻结 E 因此可在真实拨号上观测。
	//
	// 这也是 r10 复审 F1 的事实版本：③ 里"真实 Dial 上只能观测到条目当前值"只对
	// **刷新派生** fatal 成立，不能推广到升级响应判死。变异自测：把 `codex.go:1273`
	// 的 `p.failureEpoch` 改成 `e.failureEpoch.Load()` ⇒ 本条与 ③ 同时红。
	t.Run("real_dial_reports_frozen_epoch", func(t *testing.T) {
		// 402 + deactivated_workspace：SDK 升级失败体的判死形状（`dialErrBody` 读到的
		// 就是这一段），命中 `accountTerminalCodes` ⇒ `*AccountDisabledError`。
		const fatalBody = `{"error":{"message":"Payment Required","code":"deactivated_workspace"},"status":402}`
		var (
			pathMu sync.Mutex
			paths  []string // 每次握手记一条 path：既钉官方端点，也钉"恰一次"重拨次数
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pathMu.Lock()
			paths = append(paths, r.URL.Path)
			pathMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(fatalBody))
		}))
		t.Cleanup(srv.Close)

		var mu sync.Mutex
		var got []CredentialFailure
		recorder := func(ev CredentialFailure) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, ev)
		}
		// 官方端点固定为 `wss://chatgpt.com/backend-api/codex/responses`；测试 transport
		// 只改 host/scheme（path 原样保留），故上游看到的仍是官方 path。
		a := NewCodex(recorder, testEgressPool(newOfficialRewriteTransport(t, srv.URL)), nil, RotationDeps{})

		cred := &domain.AccountCredential{AccountID: 31, PATKey: "pat-real-dial", IdentityRevision: 3, FailureEpoch: 1}
		p := mustPrepare(t, a, cred)
		require.Equal(t, int64(1), p.failureEpoch, "Prepare 冻结来源 E")

		// recover：凭据内容不变（同签名）⇒ 复用同一条目并把 E 抬到 2；句柄仍冻结在 1。
		bumped := *cred
		bumped.FailureEpoch = 2
		eBumped, err := a.entryFor(&bumped)
		require.NoError(t, err)
		require.Same(t, p.entry, eBumped, "同签名复用同一条目")
		require.Equal(t, int64(2), p.entry.failureEpoch.Load(),
			"条目当前 E 已是 2 —— 请求级证据若回读它就会变成 2（本用例的鉴别前提）")

		_, err = a.DialPrepared(context.Background(), p, a.DirectEgress(), codexsdk.Identity{})
		require.Error(t, err)
		var ad *codexsdk.AccountDisabledError
		require.True(t, errors.As(err, &ad), "升级响应体经唯一判死入口折算成账号级终止：%v", err)
		require.Equal(t, "deactivated_workspace", ad.Detail, "判死码原样进错误值（留痕面）")
		require.True(t, IsFatal(err), "fatal 集 ⇒ 网关据此摘号（A1）")

		mu.Lock()
		events := append([]CredentialFailure(nil), got...)
		mu.Unlock()
		require.Len(t, events, 1,
			"升级响应判死**不**触发 Auth 回调 ⇒ 请求级翻译独占 CAS，恰一次上报")
		require.Equal(t, int64(31), events[0].AccountID)
		require.Equal(t, int64(3), events[0].SourceRevision, "请求级证据用冻结的 K")
		require.Equal(t, int64(1), events[0].SourceFailureEpoch,
			"真实 Dial 的请求级证据用**冻结**的 E（Prepare 时的 1），绝不回读条目当前值（此刻是 2）")

		pathMu.Lock()
		seen := append([]string(nil), paths...)
		pathMu.Unlock()
		require.Equal(t, []string{"/backend-api/codex/responses"}, seen,
			"升级面打官方端点；PAT 不轮转 ⇒ 恰一次握手（不多余重拨）")
	})
}
