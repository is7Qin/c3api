// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// F1（P6 修复）：SIWC **忽略会话簿**。
//
// 事实链：proxy 的身份装配点只判「这次预留是不是会话路径 ∧ 有没有对话标识」
// （`bookRequest`），**不**判凭据类型 ⇒ 带 `Session-Id`/`Thread-Id`/`prompt_cache_key`
// 的请求会给 SIWC 也装上 `CallRequest.Book`。而 SDK 对「平台面 + WithConversation」
// 是显式拒绝（`ErrSIWCProfileUnsupported`），那个错误不是 `*DialError` ⇒ 分类读成
// 连接级失败 ⇒ 客户端 5xx。触发面是**主路径**，所以豁免必须落在身份装配点本身。
//
// 本文件钉住两件事：
//  1. `Prepared.IgnoresConversationBook()` 的判据只在适配层（proxy 侧 AST 门禁
//     禁止凭据类型分支）；
//  2. WS 与 HTTP 两个面都真的不碰会话簿——HTTP 面连 `Prepare` 都不调（既不只读
//     也不推进存储），WS 面只给 `WithFirstFrame`（否则 SDK 会在拨号阶段拒绝）。
//
// 判据一律是**可观测**的：存储替身的调用次数 + 拨号错误的哨兵身份。对照臂
// （codex-oauth 同输入）必须仍然走会话簿，否则「豁免」会变成「会话簿整条失效」。

// countingConvStore 会话簿存储替身：只数调用次数（本文件不关心记录内容）。
//
// `Open` 恒按新建返回（与 chanConvStore 同形），`SaveTurns` 照常回成功——这样计数
// 只反映「身份装配阶段有没有读存储」。
type countingConvStore struct {
	mu    sync.Mutex
	opens int
	loads int
	saves int
}

func (s *countingConvStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens + s.loads + s.saves
}

func (s *countingConvStore) Open(_ context.Context, _ codexsdk.ConversationKey, fresh codexsdk.ConversationRecord) (codexsdk.ConversationRecord, bool, error) {
	s.mu.Lock()
	s.opens++
	s.mu.Unlock()
	return fresh, true, nil
}

func (s *countingConvStore) Advance(_ context.Context, _ codexsdk.ConversationKey, _, _ uint64, _ string) (codexsdk.ConversationRecord, error) {
	return codexsdk.ConversationRecord{}, nil
}

func (s *countingConvStore) Load(_ context.Context, _ codexsdk.ConversationKey, _ uint64) (codexsdk.ConversationRecord, bool, codexsdk.TurnRecord, bool, error) {
	s.mu.Lock()
	s.loads++
	s.mu.Unlock()
	return codexsdk.ConversationRecord{}, false, codexsdk.TurnRecord{}, false, nil
}

func (s *countingConvStore) SaveTurns(_ context.Context, batch []codexsdk.TurnWrite) ([]codexsdk.TurnResult, error) {
	s.mu.Lock()
	s.saves++
	s.mu.Unlock()
	out := make([]codexsdk.TurnResult, len(batch))
	for i, w := range batch {
		out[i] = codexsdk.TurnResult{Conv: w.Conv, Turn: w.Rec, OK: true}
	}
	return out, nil
}

// errNoNetworkInTest 出口替身的固定错误：本文件永不出网。
var errNoNetworkInTest = errors.New("sdkbridge test: no network")

// bookCase 一次调用的原料：带对话标识的 Book（恒非 nil）+ 非零槽位句柄 + 首帧。
//
// 出口替身**必失败**是刻意的：本文件只证明身份装配，不证明上游可达；拨号失败发生在
// 身份装配**之后**，因此不会掩盖「有没有走会话簿」的读数。
type bookCase struct {
	codex *Codex
	eg    *egress.Client
	prep  Prepared
	call  CallRequest
	store *countingConvStore
}

// newBookCase 用给定凭据准备句柄并连上必失败的出口。
//
// 首帧是**合法**的平台面体（能过 SDK 的本地整形）：用例必须能区分"因为帧非法被拒"
// 与"因为 WithConversation 被拒"，否则断言会因错误的理由变绿。
func newBookCase(t *testing.T, cred *domain.AccountCredential) (bookCase, error) {
	t.Helper()
	store := &countingConvStore{}
	book := newTestBook(store)
	frame := []byte(`{"model":"gpt-5","input":"hi"}`)
	thread := NewThreads(RotatePolicy{WMaxLo: 1, WMaxHi: 1}).Open("inst-under-test")
	call := CallRequest{
		Thread: thread,
		Book: book.Call(BookRequest{
			CacheDomain: "cfg:1", APIKeyID: 3, ConversationID: "conv-1",
			InstallationID: "inst-under-test",
		}, frame),
		Frame: frame,
	}
	eg := testEgressPool(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errNoNetworkInTest
	})).Direct()
	codex := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{})
	prep, err := codex.Prepare(cred)
	return bookCase{codex: codex, eg: eg, prep: prep, call: call, store: store}, err
}

// oauthBookCred 对照臂凭据：codex-oauth，`OAuthExpiresAt` 为 nil（"未知"）⇒
// buildAuth 预置单参 at，不触发刷新网络。
func oauthBookCred() *domain.AccountCredential {
	return &domain.AccountCredential{
		AccountID: 8, CredentialType: credential.TypeCodexOAuth,
		OAuthToken: "codex-at", OAuthRefreshToken: "rt-1",
	}
}

// TestCodexSIWCIgnoresConversationBook WS 面：SIWC + 非 nil Book ⇒ 会话簿零调用、
// 身份走槽位路径、拨号不带 WithConversation（否则 SDK 会在拨号前以
// `ErrSIWCProfileUnsupported` 拒绝）。
//
// 对照臂在同一条用例里：codex-oauth 同输入仍走会话簿（存储被读到）。
func TestCodexSIWCIgnoresConversationBook(t *testing.T) {
	ctx := context.Background()

	c, err := newBookCase(t, siwcTestCred())
	require.NoError(t, err)
	require.True(t, c.prep.IgnoresConversationBook(), "SIWC 必须豁免会话簿（平台面 store=false）")
	require.NotNil(t, c.call.Book, "前提：调用方按对话标识装了 Book（proxy 不判凭据类型）")

	slotIdentity := c.call.Thread.identity(c.call.Frame)
	id, opts := c.call.wsIdentity(c.prep)
	require.Equal(t, slotIdentity, id, "SIWC 的 WS 身份必须来自槽位句柄（会话簿不参与）")
	require.Len(t, opts, 1, "SIWC 只允许 WithFirstFrame 这一项（WithConversation 会触发平台面拒绝）")

	_, dialErr := c.codex.DialCall(ctx, c.prep, c.eg, c.call)
	require.Error(t, dialErr, "出口替身必失败：本用例不出网")
	require.NotErrorIs(t, dialErr, codexsdk.ErrSIWCProfileUnsupported,
		"拨号不得带 WithConversation：该错误只可能来自平台面 + 会话簿")
	require.NotErrorIs(t, dialErr, codexsdk.ErrInvalidRequestBody,
		"首帧必须能过 SDK 本地整形，否则上面的断言会因错误的理由变绿")
	require.Zero(t, c.store.count(), "SIWC 的 WS 面不得读/写会话簿存储")

	// 对照臂：codex-oauth 同输入仍走会话簿。
	o, err := newBookCase(t, oauthBookCred())
	require.NoError(t, err)
	require.False(t, o.prep.IgnoresConversationBook(), "对照臂：codex-oauth 不豁免")

	oauthID, oauthOpts := o.call.wsIdentity(o.prep)
	require.NotEqual(t, o.call.Thread.identity(o.call.Frame), oauthID,
		"会话路径的身份由会话簿合成，不是槽位身份")
	require.Len(t, oauthOpts, 1)
	_, oauthErr := o.codex.DialCall(ctx, o.prep, o.eg, o.call)
	require.Error(t, oauthErr, "对照臂同样不出网")
	require.NotErrorIs(t, oauthErr, codexsdk.ErrSIWCProfileUnsupported, "codex 面没有平台面拒绝")
	require.Positive(t, o.store.count(), "对照臂必须真的走过会话簿（存储被读）")

	// 反例收口：两条臂用的是同一份输入，只有凭据类型不同。
	require.Equal(t, c.call.Frame, o.call.Frame)
	require.NotNil(t, o.call.Book)
}

// TestCodexSIWCConversationBookHTTPIgnoresPrepare HTTP 面：SIWC **不调** Book.prepare
// （既不只读也不推进会话簿）；对照臂 codex-oauth 的存储读 > 0。
func TestCodexSIWCConversationBookHTTPIgnoresPrepare(t *testing.T) {
	ctx := context.Background()

	c, err := newBookCase(t, siwcTestCred())
	require.NoError(t, err)

	id := c.call.httpIdentity(ctx, c.prep)
	require.Equal(t, c.call.Thread.identity(c.call.Frame), id,
		"SIWC 的 HTTP 身份必须来自槽位句柄")
	require.Zero(t, c.store.count(), "SIWC 的 HTTP 面不得调 Book.prepare（零存储往返）")

	o, err := newBookCase(t, oauthBookCred())
	require.NoError(t, err)

	oauthID := o.call.httpIdentity(ctx, o.prep)
	require.NotEqual(t, o.call.Thread.identity(o.call.Frame), oauthID,
		"对照臂：会话路径的身份由会话簿 Prepare 合成")
	require.Positive(t, o.store.count(), "对照臂必须真的调过 Book.prepare（存储被读）")
}
