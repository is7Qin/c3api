// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// credential_failure_dropped_warn_test.go 是 B3 的验收（spec §9 V12）：失效判决在
// **七个丢弃落点**各留一条 Warn（五个 distinct reason，`dropped_entry_superseded`
// 覆盖三个落点），字段集固定 `account_id` / `source_identity_revision` /
// `source_failure_epoch` / `reason`，文案固定 `credential failure dropped`。
//
// 落点清单（每条子用例对应一个，注释里标出生产位置）：
//
//	① dropped_already_failed        failure.go   账号已失效的性能短路
//	② dropped_not_responses_provider failure.go  非 responses provider 凭据
//	③ dropped_duplicate             codex.go     reportCredentialEvent 的 CAS 去重败者
//	④ dropped_entry_superseded      codex.go     reportCredentialEvent 的 isCurrent 门
//	⑤ dropped_entry_superseded      codex.go     FatalPrepared 的 isCurrent 门
//	⑥ dropped_entry_superseded      codex.go     reportConfigFailure 的 supersededBy 门
//	⑦ dropped_stale_retry           failure_retry.go 重试车道的来源 K 围栏
//
// 文案与 reason 值用**字面量**断言（不从生产常量取——否则改文案时测试会跟着绿）。
// 限频口径另有一条子用例：同 (账号, reason) 1/min 内一条、不同 reason 键互不抑制
// （`platform_generic_400` 的既有 WARN 仍绿）。

import (
	"context"
	"errors"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

const (
	// wantDroppedWarnMessage 丢弃 Warn 的固定文案字面量（日志面契约）。
	wantDroppedWarnMessage = "credential failure dropped"
)

// droppedWarnKeys 丢弃 Warn 行的完整键集（caller/level/msg/ts + 4 个字段）。
var droppedWarnKeys = []string{
	"caller", "level", "msg", "ts",
	"account_id", "source_identity_revision", "source_failure_epoch", "reason",
}

// droppedWarns 只取丢弃类 Warn 行（同一文件里可能还有别的 WARN，例如判死观测）。
func droppedWarns(t *testing.T, path string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, rec := range parseWarnLines(t, readEpochLog(t, path)) {
		if rec["msg"] == wantDroppedWarnMessage {
			out = append(out, rec)
		}
	}
	return out
}

// requireDroppedWarn 断言某个 reason 恰一条丢弃 Warn，且字段取值/键集精确。
func requireDroppedWarn(t *testing.T, path string, accountID, srcRev, srcEpoch int64, reason string) {
	t.Helper()
	var matched []map[string]any
	for _, rec := range droppedWarns(t, path) {
		if rec["reason"] == reason {
			matched = append(matched, rec)
		}
	}
	require.Len(t, matched, 1, "reason=%s 恰一条丢弃 Warn", reason)
	rec := matched[0]
	require.Equal(t, "warn", rec["level"])
	require.Len(t, rec, len(droppedWarnKeys), "日志行键集精确")
	for _, k := range droppedWarnKeys {
		require.Contains(t, rec, k, "缺字段 %s", k)
	}
	require.Equal(t, float64(accountID), rec["account_id"])
	require.Equal(t, float64(srcRev), rec["source_identity_revision"], "来源 K 必须留痕")
	require.Equal(t, float64(srcEpoch), rec["source_failure_epoch"], "来源 E 必须留痕")
}

// dropWarnEntry 构造一条只带签名的 SIWC 条目（不进表 ⇒ isCurrent 为假）。
func dropWarnEntry(accountID int64) *codexEntry {
	cred := siwcTestCred()
	cred.AccountID = accountID
	e := newSIWCEntry(cred)
	e.credType = credential.TypeSIWC
	return e
}

// newDropWarnCodex 带 logger 的适配层实例（丢弃 Warn 断言用；不接失效回调）。
func newDropWarnCodex(t *testing.T, opts ...Options) (*Codex, string) {
	t.Helper()
	logger, path := newEpochTestLogger(t)
	return NewCodex(nil, testEgressPool(nil), nil, RotationDeps{Log: logger}, opts...), path
}

// nonPlatformFatal 非平台面判死错误：不产生 `platform_generic_400` 判死观测，
// 于是日志里只剩丢弃类 Warn（断言互不干扰）。
func nonPlatformFatal() error {
	return &codexsdk.RefreshOAuthError{Code: "invalid_grant"}
}

func TestCredentialFailureDroppedWarns(t *testing.T) {
	ctx := context.Background()
	fatal := nonPlatformFatal()

	t.Run("already_failed", func(t *testing.T) {
		// ① failure.go：账号已失效（failed_at 已置）⇒ 性能短路 + 留痕。
		store := &epochRetryStore{acct: newFencedFailureAccount(1, 1)}
		store.acct.FailedAt = new(time.Now())
		logger, path := newEpochTestLogger(t)
		deps := FailureDeps{
			Store: store, Failer: &retryFakeFailer{}, Latch: newRetryFakeLatch(), Log: logger,
			WarnGate: NewWarnGate(credentialWarnInterval, nil),
		}
		require.NoError(t, HandleFailure(ctx, deps, failEvent(7, 1, fatal)))
		requireDroppedWarn(t, path, 7, 1, 1, "dropped_already_failed")
	})

	t.Run("not_responses_provider", func(t *testing.T) {
		// ② failure.go：凭据类型不是 responses provider ⇒ 失效链无账号级动作可用。
		store := &epochRetryStore{acct: newFencedFailureAccount(1, 1)}
		store.acct.Template.CredentialType = credential.TypeAPIKey
		store.acct.Ext = &domain.AccountExt{CredentialType: credential.TypeAPIKey}
		logger, path := newEpochTestLogger(t)
		deps := FailureDeps{
			Store: store, Failer: &retryFakeFailer{}, Latch: newRetryFakeLatch(), Log: logger,
			WarnGate: NewWarnGate(credentialWarnInterval, nil),
		}
		require.NoError(t, HandleFailure(ctx, deps, failEvent(7, 1, fatal)))
		requireDroppedWarn(t, path, 7, 1, 1, "dropped_not_responses_provider")
	})

	t.Run("duplicate", func(t *testing.T) {
		// ③ codex.go：同一条目的同一 fatal 已上报 ⇒ CAS 去重败者。
		a, path := newDropWarnCodex(t)
		e := dropWarnEntry(41)
		a.reportCredentialEvent(e, 2, 3, fatal, false)
		a.reportCredentialEvent(e, 2, 3, fatal, false) // 败者：dropped_duplicate
		requireDroppedWarn(t, path, 41, 2, 3, "dropped_duplicate")
	})

	t.Run("report_credential_event_superseded", func(t *testing.T) {
		// ④ codex.go：来源条目已不是当前条目（表里没有它）⇒ 不发账号级动作。
		a, path := newDropWarnCodex(t)
		a.reportCredentialEvent(dropWarnEntry(42), 4, 5, fatal, false)
		requireDroppedWarn(t, path, 42, 4, 5, "dropped_entry_superseded")
		require.Empty(t, droppedWarnsForReason(t, path, "dropped_duplicate"), "胜者分支不得报重复")
	})

	t.Run("fatal_prepared_superseded", func(t *testing.T) {
		// ⑤ codex.go：FatalPrepared 的 isCurrent 门（WS 判死帧来自旧条目）。
		a, path := newDropWarnCodex(t)
		a.FatalPrepared(Prepared{entry: dropWarnEntry(43), srcRev: 6, failureEpoch: 7}, fatal)
		requireDroppedWarn(t, path, 43, 6, 7, "dropped_entry_superseded")
	})

	t.Run("config_failure_superseded", func(t *testing.T) {
		// ⑥ codex.go：reportConfigFailure 的 supersededBy 门（表里已有更新的身份）。
		a, path := newDropWarnCodex(t)
		stale := &domain.AccountCredential{AccountID: 44, PATKey: "pat-stale", IdentityRevision: 1, FailureEpoch: 8}
		current := &domain.AccountCredential{AccountID: 44, PATKey: "pat-current", IdentityRevision: 9, FailureEpoch: 1}
		_, err := a.clients.Entry(current.AccountID, credSig(current), current.IdentityRevision, current.FailureEpoch,
			func(*codexEntry) (codexsdk.Auth, error) { return codexsdk.PAT(current.PATKey), nil })
		require.NoError(t, err)

		a.reportConfigFailure(stale, errors.New("credentials incomplete"))
		requireDroppedWarn(t, path, 44, 1, 8, "dropped_entry_superseded")
	})

	t.Run("stale_retry", func(t *testing.T) {
		// ⑦ failure_retry.go：重试车道的来源 K 与库里当前 K 不等。
		acct := newFencedFailureAccount(3, 1) // 库里已经是 K=3
		store := &epochRetryStore{acct: acct}
		fp, err := canonicalFingerprint(acct)
		require.NoError(t, err)
		logger, path := newEpochTestLogger(t)
		deps := FailureDeps{
			Store: store, Failer: &retryFakeFailer{}, Log: logger,
			WarnGate: NewWarnGate(credentialWarnInterval, nil),
		}
		requeued := handleRetryOnce(ctx, failureRetryTask{
			accountID: 7, fingerprint: fp, identityRevision: 2, failureEpoch: 5,
			reason: "fatal", source: domain.FailureSourceSDK, deps: deps,
		})
		require.False(t, requeued, "陈旧重试不重投")
		require.Zero(t, store.casCalls, "陈述丢弃 ⇒ 不 CAS")
		requireDroppedWarn(t, path, 7, 2, 5, "dropped_stale_retry")
	})

	t.Run("gate_rate_limits_per_reason", func(t *testing.T) {
		// 限频：同 (账号, reason) 1/min 一条；reason 键隔离 ⇒ 同账号的
		// `platform_generic_400` 判死 WARN 不被丢弃类 Warn 抑制（V12 的隔离判据）。
		base := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
		now := base
		gate := NewWarnGate(credentialWarnInterval, func() time.Time { return now })
		a, path := newDropWarnCodex(t, Options{WarnGate: gate})
		e := dropWarnEntry(71)
		prep := Prepared{entry: e, srcRev: 1, failureEpoch: 1}

		a.FatalPrepared(prep, fatal)
		a.FatalPrepared(prep, fatal) // 同 (账号, reason) 1 分钟内：抑制
		require.Len(t, droppedWarnsForReason(t, path, "dropped_entry_superseded"), 1, "同账号同 reason 1/min")

		// reason 键隔离：同一账号、同一分钟内，判死观测照常打出（不同 reason 键）。
		a.warnPlatformGenericRevoked(e, platformGenericFatal(true))
		require.Len(t, parseWarnLines(t, readEpochLog(t, path)), 2,
			"platform_generic_400 与 dropped_entry_superseded 是不同 reason 键，互不抑制")

		// 时间推进一个窗口：同账号可再打一条（时间源是门的构造期依赖，不用 sleep）。
		now = base.Add(2 * time.Minute)
		a.FatalPrepared(prep, fatal)
		require.Len(t, droppedWarnsForReason(t, path, "dropped_entry_superseded"), 2, "过窗口后再打一条")
	})
}

// droppedWarnsForReason 按 reason 过滤丢弃 Warn 行。
func droppedWarnsForReason(t *testing.T, path, reason string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, rec := range droppedWarns(t, path) {
		if rec["reason"] == reason {
			out = append(out, rec)
		}
	}
	return out
}
