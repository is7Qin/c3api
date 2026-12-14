// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

// failure_epoch_test.go 是失效判决代际 E 在**适配层**的两条验收（spec 2026-11-28
// §6 的 V9 与 V7）。仓库层的 V1~V6/V8/V10~V12 在
// internal/repository/pg_failure_epoch_test.go（真 PG）；这两条不需要 PG：
//
//   - V9 判的是**冻结**：`failureRetryTask` 把 (K, E) 在入队时与事件**同批**带走，
//     重试执行时用冻结值、不现读。漏冻结会让 CAS 收到 expectedEpoch=0 ⇒ E guard 恒假
//     ⇒ 该失效的账号永远失效不了（漏判，比本单修的误判更危险）。
//   - V7 判的是**行为**：装配了 Latch+CAS 存储就走 CAS 分支（不触发降级 Warn）；
//     未装配就走兜底并触发 Warn。刻意**不**断言日志字面量形状——那种断言在
//     latchStore 别处变 nil 时仍然绿（spec §6 V7 的"弱护栏"注）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// epochRetryStore 是重试面的最小 CAS 存储：记录 CAS 收到的 (K, E)，并按两维判陈旧
// （与 repository.FailAccountCAS 同语义）。**逐维判**是关键：只判 K 的实现会让
// "漏冻结 E" 在替身上静默通过，V9 就成了空话。
type epochRetryStore struct {
	mu       sync.Mutex
	acct     *domain.Account
	casCalls int
	// fallbackCalls 降级路径（SetAccountFailed）的调用次数：围栏分支必须为 0。
	fallbackCalls int
	gotK          []int64
	gotE          []int64
}

func (s *epochRetryStore) GetAccount(context.Context, int64) (*domain.Account, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *s.acct
	if s.acct.Template != nil {
		t := *s.acct.Template
		cp.Template = &t
	}
	if s.acct.Ext != nil {
		e := *s.acct.Ext
		cp.Ext = &e
	}
	return &cp, nil
}

func (s *epochRetryStore) GetAccountGroups(context.Context, int64) ([]int64, error) {
	return nil, nil
}

// SetAccountFailed 满足 FailureStore（降级路径用）；围栏分支不该调它——V7 用它反证。
func (s *epochRetryStore) SetAccountFailed(context.Context, int64, time.Time, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fallbackCalls++
	return nil
}

func (s *epochRetryStore) FailAccountCAS(_ context.Context, _ int64, expectedK, expectedE int64, source string, _ time.Time, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.casCalls++
	s.gotK = append(s.gotK, expectedK)
	s.gotE = append(s.gotE, expectedE)
	if s.acct.IdentityRevision != expectedK || s.acct.FailureEpoch != expectedE {
		return errEpochStale()
	}
	s.acct.LifecycleRevision++
	s.acct.FailureEpoch++
	s.acct.FailedAt = new(time.Now())
	if source != "" {
		s.acct.FailureSource = &source
	}
	return nil
}

// errEpochStale 必须**带 storeerr.ErrStaleIdentityRevision**：handleRetryOnce 按
// errors.Is 分流，非瞬态错误才不重投。裸 error 会被当成瞬态 → 重投，用例判据就变成在测
// 重投语义而不是冻结语义。
func errEpochStale() error {
	return fmt.Errorf("%w: teststore stale", storeerr.ErrStaleIdentityRevision)
}

// TestFailureRetryFreezesFailureEpoch 是 V9：入队时冻结 E；执行前把账号的 E 人为推进，
// 重试仍必须用**冻结值**。
//
// 判据分三层（缺一层这条用例就能被"现读"实现骗过）：
//  1. CAS 收到的 E **等于入队时那一格**（不是执行时现读的新值）；
//  2. 任务因此被判陈旧、**没有**改动账号（现读会让它"意外成功"）；
//  3. 反证：同一次重试若带当下 E 则能成功——证明第 2 条不是"CAS 根本不会成功"。
func TestFailureRetryFreezesFailureEpoch(t *testing.T) {
	tpl := &domain.Template{ID: 10, BaseURL: "https://api.openai.com", CredentialType: credential.TypeCodexOAuth}
	acct := &domain.Account{
		ID: 7, TemplateID: 10, Template: tpl, UpstreamKey: "sk",
		LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1,
		Ext: &domain.AccountExt{CredentialType: credential.TypeCodexOAuth},
	}
	store := &epochRetryStore{acct: acct}
	fp, err := canonicalFingerprint(acct)
	require.NoError(t, err)

	// 入队时的冻结值（= HandleFailure 里 expectedRev/expectedEpoch 的来源）。
	const frozenK, frozenE = int64(1), int64(1)
	deps := FailureDeps{Store: store, Failer: &retryFakeFailer{}, Latch: newRetryFakeLatch()}

	// 执行前：账号的 E 前进（管理面 recover、或另一条判决已落库）。
	store.mu.Lock()
	store.acct.FailureEpoch = 2
	store.mu.Unlock()

	task := failureRetryTask{
		accountID: 7, fingerprint: fp, identityRevision: frozenK, failureEpoch: frozenE,
		reason: "fatal", source: domain.FailureSourceSDK, deps: deps,
	}
	require.False(t, handleRetryOnce(context.Background(), task), "陈旧判决不重投")

	store.mu.Lock()
	gotKs, gotEs := append([]int64(nil), store.gotK...), append([]int64(nil), store.gotE...)
	finalE, finalCalls := store.acct.FailureEpoch, store.casCalls
	store.mu.Unlock()

	require.Equal(t, 1, finalCalls, "重试必须真的走到 CAS（否则下面的断言是空话）")
	require.Equal(t, frozenK, gotKs[0], "V9：CAS 收到的 K 必须是冻结值")
	require.Equal(t, frozenE, gotEs[0],
		"V9：CAS 收到的 E 必须是**冻结值**；现读会拿到 2，围栏就随时间漂移")
	require.Equal(t, int64(2), finalE, "判决被判陈旧 ⇒ E 不得推进（现读会让它意外成功）")

	// 反证：带当下 E 的同一判决能落地——证明上面"没落库"是围栏的结果，不是 CAS 坏。
	require.NoError(t, store.FailAccountCAS(context.Background(), 7, frozenK, 2, domain.FailureSourceSDK, time.Now(), "fatal"),
		"反证：同 K 同当下 E 必须能成功")
}

// TestHandleFailureDegradedPathWarns 是 V7（行为断言）：降级装配（未装配 Latch）走
// `SetAccountFailed` 兜底，并记一条 Warn「降级装配：本次失效无围栏保护」；装配了
// Latch + CAS 存储时走围栏分支，**不**触发那条 Warn。
//
// 为什么不判字面量形状：那类断言在 `deps.Latch` 别处变 nil 时仍绿（它只证明"有个人写了
// 这条日志"）。这里判的是**走哪条分支**（CAS 是否被调用 / 兜底写是否被调用）＋"降级时
// 必须留痕"，两者合起来才说明装配缺陷可见。
func TestHandleFailureDegradedPathWarns(t *testing.T) {
	log, logPath := newEpochTestLogger(t)

	fatal := errors.New("bps auth fatal")

	// ── 降级装配：无 Latch ⇒ 兜底写 + Warn ──
	fallback := &fakeStore{}
	degraded := HandleFailure(context.Background(),
		FailureDeps{Store: fallback, Failer: &fakeFailer{}, Log: log},
		failEvent(7, 1, fatal))
	require.NoError(t, degraded)
	fallback.mu.Lock()
	fallbackCalls := fallback.calls
	fallback.mu.Unlock()
	require.Equal(t, 1, fallbackCalls, "降级装配必须走 SetAccountFailed 兜底")
	require.Contains(t, readEpochLog(t, logPath), "降级装配",
		"降级装配必须留可见痕迹（否则 recover 被静默撤销时无人能查）")

	// ── 围栏装配：Latch + CAS 存储 ⇒ 走 CAS，不触发降级 Warn ──
	store := &epochRetryStore{acct: &domain.Account{
		ID: 7, TemplateID: 10, UpstreamKey: "sk", LifecycleRevision: 1, IdentityRevision: 1, FailureEpoch: 1,
		Template: &domain.Template{ID: 10, BaseURL: "https://api.openai.com", CredentialType: credential.TypeCodexOAuth},
		Ext:      &domain.AccountExt{CredentialType: credential.TypeCodexOAuth, CodexOAuthToken: new("at"), CodexOAuthRefreshToken: new("rt")},
	}}
	require.NoError(t, HandleFailure(context.Background(),
		FailureDeps{Store: store, Failer: &fakeFailer{}, Latch: newRetryFakeLatch(), Log: log},
		failEvent(7, 1, fatal)))
	store.mu.Lock()
	fencedCalls := store.casCalls
	store.mu.Unlock()
	require.Equal(t, 1, fencedCalls, "装配了 Latch+CAS 存储必须走围栏分支")
	store.mu.Lock()
	fencedFallback := store.fallbackCalls
	store.mu.Unlock()
	require.Zero(t, fencedFallback, "围栏分支不得回落 SetAccountFailed")
	require.Equal(t, 1, strings.Count(readEpochLog(t, logPath), "降级装配"),
		"围栏分支不得**新增**降级 Warn（上面那次降级已经留下一条，故判次数而非出现与否）")
}

// newEpochTestLogger 建一个写临时文件的 logger，并返回路径供断言（Windows 上文件句柄
// 不关就无法删除，故在 Cleanup 里关闭）。
func newEpochTestLogger(t *testing.T) (*logx.Logger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "epoch.log")
	log, err := logx.New("warn", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	return log, path
}

func readEpochLog(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(body)
}
