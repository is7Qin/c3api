// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// 平台面通用 400 判死的 WARN 面（spec `siwc-expired-token-refresh` §3.2.3 / V6）：
// 只在 `*AuthPermanentlyRevokedError{Kind: PlatformGenericBadRequest}` 上打一条
// 限频 WARN（按账号 1/min，表挂 Codex 实例），字段/判据/时间源都钉在用例里。
//
// 文案与 `trigger` 值用**字面量**断言（不从生产常量取——否则改文案时测试会跟着
// 绿，日志面契约就失去意义）。

import (
	"encoding/json"
	"testing"
	"time"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
)

const (
	// wantGeneric400WarnMessage 是日志面固定文案字面量。
	wantGeneric400WarnMessage = "siwc credential permanently revoked by platform generic 400"
	// wantGeneric400Trigger 是 trigger 字段字面量。
	wantGeneric400Trigger = "platform_generic_400"
)

// generic400Entries 判死 WARN 行的完整键集（caller/level/msg/ts + 6 个字段）。
var generic400WarnKeys = []string{
	"caller", "level", "msg", "ts",
	"account_id", "credential_type", "expires_at", "refresh_attempted", "expiry_unknown", "trigger",
}

// platformGenericFatal 平台面 generic-400 判死错误（SDK 契约：Kind + Code + Raw
// 必须同时填——`Error()`/`RawJSON()` 都从 Code/Raw 取）。
func platformGenericFatal(refreshAttempted bool) error {
	return &codexsdk.AuthPermanentlyRevokedError{
		Kind:             codexsdk.PlatformGenericBadRequest,
		Code:             "bad_request",
		Raw:              []byte(`{"error":{"message":"Bad Request","type":null,"code":null,"param":null},"status":400}`),
		RefreshAttempted: refreshAttempted,
	}
}

// newGeneric400WarnCodex 构造带 logger 的适配层实例 + 一条 SIWC 条目（凭据类型与
// 过期时刻由调用方决定；条目不进表——WARN 判据不依赖 isCurrent）。
//
// opts 透传给 NewCodex：限频门的时钟注入走 `Options{WarnGate: NewWarnGate(interval,
// 注入的 now)}`（B3——时间源是门的构造期依赖，实例上不再有 `warnNow` 字段）。
func newGeneric400WarnCodex(t *testing.T, accountID int64, expiresAt *time.Time, opts ...Options) (*Codex, *codexEntry, string) {
	t.Helper()
	logger, path := newEpochTestLogger(t)
	a := NewCodex(nil, testEgressPool(nil), nil, RotationDeps{Log: logger}, opts...)
	cred := siwcTestCred()
	cred.AccountID = accountID
	e := newSIWCEntry(cred)
	e.credType = credential.TypeSIWC
	if expiresAt != nil {
		v := *expiresAt
		e.expiresAt.Store(&v)
	}
	return a, e, path
}

// TestWarnPlatformGenericRevokedFields 判死 WARN 的日志面契约：固定文案 +
// 精确键集 + 六个字段的取值（含 `refresh_attempted` 取**实测值**）。
func TestWarnPlatformGenericRevokedFields(t *testing.T) {
	expiresAt := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
	a, e, path := newGeneric400WarnCodex(t, 7, &expiresAt)

	a.warnPlatformGenericRevoked(e, platformGenericFatal(true))

	log := readEpochLog(t, path)
	require.Contains(t, log, wantGeneric400WarnMessage, "固定文案逐字")
	var recs []map[string]any
	recs = parseWarnLines(t, log)
	require.Len(t, recs, 1, "一次判死 ⇒ 恰一条 WARN")
	rec := recs[0]
	require.Equal(t, "warn", rec["level"])
	require.Len(t, rec, len(generic400WarnKeys), "日志行键集精确")
	for _, k := range generic400WarnKeys {
		require.Contains(t, rec, k, "缺字段 %s", k)
	}
	require.Equal(t, float64(7), rec["account_id"])
	require.Equal(t, "siwc", rec["credential_type"], "credential_type 取条目定型值")
	require.Equal(t, wantGeneric400Trigger, rec["trigger"], "trigger 是日志面契约")
	require.Equal(t, true, rec["refresh_attempted"], "refresh_attempted 取 SDK 实测值")
	require.Equal(t, false, rec["expiry_unknown"], "槽里有真实过期时刻 ⇒ 未知=false")
	require.Equal(t, "2026-08-18T15:30:00.000Z", rec["expires_at"], "expires_at = 条目槽的 RFC3339")

	// `refresh_attempted` 是实测值，不硬编码：SDK 报 false（被拒凭据已被别的请求
	// 替换、本次跳过刷新）时必须照样写 false。
	a.warnGate.Reset(7, platformGeneric400Trigger) // 放开限频（同账号在 1 分钟内）
	a.warnPlatformGenericRevoked(e, platformGenericFatal(false))
	recs = parseWarnLines(t, readEpochLog(t, path))
	require.Len(t, recs, 2)
	require.Equal(t, false, recs[1]["refresh_attempted"], "false 也是合法实测值")
}

// TestWarnPlatformGenericRevokedExpiryUnknown 过期时刻未知（存量 siwc 账号
// `codex_oauth_expires_at IS NULL`，R3）：`expires_at` 写 null + `expiry_unknown=true`。
func TestWarnPlatformGenericRevokedExpiryUnknown(t *testing.T) {
	a, e, path := newGeneric400WarnCodex(t, 9, nil)

	a.warnPlatformGenericRevoked(e, platformGenericFatal(true))

	log := readEpochLog(t, path)
	require.Contains(t, log, `"expires_at":null`, "未知过期时刻写 null")
	recs := parseWarnLines(t, log)
	require.Len(t, recs, 1)
	require.Equal(t, true, recs[0]["expiry_unknown"], "expiry_unknown 必须显式标出")
}

// TestWarnPlatformGenericRevokedOnlyForPlatformKind CAS 胜者分支被多条 fatal 路径
// 共用：只有平台面 generic-400 才打这个 trigger，其它判死类别一条都不打。
func TestWarnPlatformGenericRevokedOnlyForPlatformKind(t *testing.T) {
	a, e, path := newGeneric400WarnCodex(t, 11, new(time.Now().Add(time.Hour)))

	// 401 判死码（既有类别，零值 Kind）。
	a.warnPlatformGenericRevoked(e, &codexsdk.AuthPermanentlyRevokedError{
		Code: "token_invalidated", Raw: []byte(`{"error":{"code":"token_invalidated"}}`),
	})
	// RT 判死（刷新被拒）。
	a.warnPlatformGenericRevoked(e, &codexsdk.RefreshOAuthError{Code: "invalid_grant"})
	// 非判死错误（普通 4xx 信封）。
	a.warnPlatformGenericRevoked(e, &codexsdk.HTTPError{StatusCode: 400})
	// nil / 非 fatal。
	a.warnPlatformGenericRevoked(e, nil)
	a.warnPlatformGenericRevoked(nil, platformGenericFatal(true))

	require.Empty(t, parseWarnLines(t, readEpochLog(t, path)),
		"只有 Kind == PlatformGenericBadRequest 才打 platform_generic_400 trigger")
}

// TestWarnPlatformGenericRevokedRateLimit 限频按 `(账号, reason)` 1/min（共享
// `WarnGate`）：同账号 1 分钟内 1 条、不同账号各自计数、时间推进后可再打（不用 sleep
// ——时间源是门的构造期依赖，测试把可推进的时钟注入门实例）。
func TestWarnPlatformGenericRevokedRateLimit(t *testing.T) {
	base := time.Date(2026, 8, 18, 15, 30, 0, 0, time.UTC)
	now := base
	gate := NewWarnGate(credentialWarnInterval, func() time.Time { return now })
	a, e, path := newGeneric400WarnCodex(t, 21, new(base.Add(time.Hour)), Options{WarnGate: gate})

	a.warnPlatformGenericRevoked(e, platformGenericFatal(true))
	a.warnPlatformGenericRevoked(e, platformGenericFatal(true)) // 同账号 1 分钟内：抑制
	require.Len(t, parseWarnLines(t, readEpochLog(t, path)), 1, "同账号 1/min")

	// 不同账号：各自计数（另一条目条目，同一实例）。
	other := newSIWCEntry(siwcTestCred())
	other.accountID = 22
	other.credType = credential.TypeCodexOAuth
	a.warnPlatformGenericRevoked(other, platformGenericFatal(true))
	require.Len(t, parseWarnLines(t, readEpochLog(t, path)), 2, "限频按账号，不跨账号")

	// 时间推进一分钟后：同账号可再打（时间源替换，不用 sleep）。
	now = base.Add(2 * time.Minute)
	a.warnPlatformGenericRevoked(e, platformGenericFatal(true))
	recs := parseWarnLines(t, readEpochLog(t, path))
	require.Len(t, recs, 3, "过窗口后同账号再打一条")
	require.Equal(t, "codex-oauth", recs[1]["credential_type"], "credential_type 逐条目取值")
}

// TestReportCredentialEventWarnOnlyOnCASWinner 判死 WARN 挂在 CAS 胜者分支上：
// 同一凭据版本重复上报（回调路径 + errors.As 路径双源）只留一条。
//
// 只数 `trigger=platform_generic_400` 的那条：B3 之后同一路径还会留下**判决丢弃**的
// Warn（胜者分支的 `dropped_entry_superseded`——本条目的条目不进表；败者的
// `dropped_duplicate`），它们各有独立 reason 键（V12 的
// `TestCredentialFailureDroppedWarns` 覆盖），不得让本用例的"只上报一次"判据失效。
func TestReportCredentialEventWarnOnlyOnCASWinner(t *testing.T) {
	a, e, path := newGeneric400WarnCodex(t, 31, new(time.Now().Add(time.Hour)))
	fatal := platformGenericFatal(true)

	a.reportCredentialEvent(e, 1, 1, fatal, false)
	a.reportCredentialEvent(e, 1, 1, fatal, false) // CAS 败者：判死 WARN 不再打

	var platform []map[string]any
	for _, rec := range parseWarnLines(t, readEpochLog(t, path)) {
		if rec["trigger"] == wantGeneric400Trigger {
			platform = append(platform, rec)
		}
	}
	require.Len(t, platform, 1, "同一条目同一 fatal 只上报一次 ⇒ 只一条判死 WARN")
	require.Equal(t, wantGeneric400WarnMessage, platform[0]["msg"])
}

// parseWarnLines 把日志文件按 JSON 行解析（键集/字段契约断言用）。
func parseWarnLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var recs []map[string]any
	for _, line := range splitNonEmptyLines(raw) {
		var rec map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "每行必须是完整 JSON：%s", line)
		recs = append(recs, rec)
	}
	return recs
}

// splitNonEmptyLines 按换行切分并丢掉空行。
func splitNonEmptyLines(raw string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == '\n' {
			if i > start {
				out = append(out, raw[start:i])
			}
			start = i + 1
		}
	}
	return out
}
