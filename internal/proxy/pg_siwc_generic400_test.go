// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 平台面通用 400 ⇒ 账号失效的全链路（spec `siwc-expired-token-refresh` §3.2 / V5）：
// 真实 PG + 真实调度器 + 真实适配层 + 真实 Proxy，只有上游与 SIWC 令牌端点打桩。
//
// 链路：过期/未知凭据 + 平台面 generic-400 → SDK 单飞刷新 + 重试一次 → 二次同形
// ⇒ `*AuthPermanentlyRevokedError{Kind: PlatformGenericBadRequest}` + `notifyAuthFatal`
// 恰一次 → `reportCredentialEvent`（CAS 胜者）→ `HandleFailure` → `FailAccountCAS`
// 落 `failed_at` + `failure_source='sdk'` → 调度快照摘除 → 下一账号服务客户端 200；
// 判死同时写一条限频 WARN（`trigger=platform_generic_400`）。
//
// 夹具口径（spec 2 §4 V4①）：凭据必须**在请求时仍陈旧**——用「刷新成功但
// `expires_in` 缺省 ⇒ 槽置未知」这条真实路径造出 stale 缓存（刷新响应不带
// expires_in，槽 = 未知 ⇒ 谓词放行、generic-400 闸门开），**不是**用「普通过期缓存」
// （那样 `Authorization` 会在发请求前先主动刷掉，闸门永远测不到）。
//
//	先导出 PG 测试 DSN（见 pgtest 包文档）
//	  go test ./internal/proxy/ -run TestSIWCPlatformGeneric400PG -v

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// siwcTokenEndpointURL 是 SIWC 刷新端点（SDK 固定；c3api 侧不可配置——
// `CODEX_REFRESH_TOKEN_URL_OVERRIDE` 只覆盖 codex 面）。
const siwcTokenEndpointURL = "https://auth.openai.com/api/accounts/oauth/token"

// platformGeneric400Body 是平台面对**过期凭据**回的通用 400 信封（证据 §7 实测形态：
// `error.type/code/param` 三键皆 null）。
const platformGeneric400Body = `{"error":{"message":"Bad Request","type":null,"code":null,"param":null},"status":400}`

func TestSIWCPlatformGeneric400PG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, time.Now()))
	require.NoError(t, repos.EnsureErrLogPartitioned(ctx, time.Now()))

	// —— 上游：按 at 分派 ——
	//   at-stale（刷新响应缺 expires_in ⇒ 槽未知）与 at-fresh（闸门刷新的产物）都回
	//   通用 400（平台面对过期凭据的形状）；at-good 是第二个（健康）账号的 at。
	var (
		upMu    sync.Mutex
		upAuths []string
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		upMu.Lock()
		upAuths = append(upAuths, auth)
		upMu.Unlock()
		switch auth {
		case "Bearer at-stale", "Bearer at-fresh":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(platformGeneric400Body))
		case "Bearer at-good":
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			for _, ev := range []string{t6RespCreated, t6RespItemEv, t6RespDone} {
				_, _ = io.WriteString(w, "data: "+ev+"\n\n")
				f.Flush()
			}
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer up.Close()
	seenAuths := func() []string {
		upMu.Lock()
		defer upMu.Unlock()
		return append([]string(nil), upAuths...)
	}

	// —— SIWC 令牌端点打桩（`http.DefaultClient.Transport` 先例见 sdkbridge 的
	// TestSIWCRotateWritebackRealRefreshOrdering）：第 1 次刷新缺 `expires_in`
	//（槽 = 未知），第 2 次（generic-400 闸门）返回真实 expiry ——
	prev := http.DefaultClient.Transport
	var tokenMu sync.Mutex
	tokenCalls := 0
	http.DefaultClient.Transport = roundTripperFuncProxy(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != siwcTokenEndpointURL {
			return http.DefaultTransport.RoundTrip(req)
		}
		tokenMu.Lock()
		tokenCalls++
		n := tokenCalls
		tokenMu.Unlock()
		// scope 必须含 `chatgpt.tokens.use.direct`（SDK 的 SIWC 材料校验）。
		body := `{"access_token":"at-stale","refresh_token":"rt-1",` +
			`"scope":"openid chatgpt.tokens.use.direct"}`
		if n > 1 {
			body = `{"access_token":"at-fresh","refresh_token":"rt-1",` +
				`"scope":"openid chatgpt.tokens.use.direct","expires_in":3600}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = prev })
	tokenCallCount := func() int {
		tokenMu.Lock()
		defer tokenMu.Unlock()
		return tokenCalls
	}

	// —— 落库：siwc 模板 + 组 + 账号 10（未知过期时刻的陈旧凭据）——
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "siwc-tpl", BaseURL: "",
		CredentialType:   credential.TypeSIWC,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	bad, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "siwc-bad", TemplateID: tpl.ID, MaxConcurrency: 4, Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, bad.ID, []int64{g.ID}))
	const siwcProfile = `{"client_id":"oaiapp_test","device_id":"dev-1",` +
		`"scope":"openid chatgpt.tokens.use.direct"}`
	_, err = repos.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{
		AccountID: bad.ID, CredentialType: credential.TypeSIWC,
		CodexOAuthToken: new("at-stale"), CodexOAuthRefreshToken: new("rt-1"),
		// 过期时刻未知（R3：存量 siwc 账号的 `codex_oauth_expires_at IS NULL`）——
		// 刷新的第一跳会把它变成「未知槽」，generic-400 闸门因此打开。
		CodexOAuthExpiresAt: nil,
		SIWCProfile:         []byte(siwcProfile),
	})
	require.NoError(t, err)

	// —— 装配：规则 + 调度器（真实 PG loader）+ 适配层（同一出口池）+ 失效链 ——
	re := rule.New(rule.Config{}, repos.Rules, nil, nil, nil)
	require.NoError(t, re.Reload(ctx))
	// 平台面出网 URL 是 api.openai.com（非 codex 后端面）：用允许平台面的假传输。
	egPool := testEgressPool(newFirstFrameGuardTransport(t, up.URL))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egPool}, repos.Groups, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	logger, logPath := newPatchWarnLogger(t)
	// 与生产装配同形：Latch 在位才走**围栏**路径（FailAccountCAS 落
	// `failure_source='sdk'`）；缺 Latch 即降级装配（SetAccountFailed 不写来源列）。
	failure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{
		Store: repos.Accounts, Failer: sched,
		Latch: &recordingLatch{LatchStore: latch.NewLatchStore()}, Log: logger,
	})
	// 轮转回写必须在位（零值 = 不落库）：过期时刻前进的断言只有真回写才能成立。
	adapter := sdkbridge.NewCodex(failure, egPool, nil, sdkbridge.RotationDeps{
		Store: repos.AccountExts, Log: logger,
	})

	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{
		"ck-1": activeKey(1, 1, g.ID),
	}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour, QuotaFlushInterval: time.Hour,
	}, repos.Usages, nil)
	t.Cleanup(func() { _ = rec.Close(context.Background()) })
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
	})
	schedCtx, schedCancel := context.WithCancel(ctx)
	require.NoError(t, sched.Start(schedCtx, nil))
	t.Cleanup(schedCancel)
	p := New(Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
	}, sched, rec, clients, auth, logger, nil, nil, Deps{Codex: adapter})
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	// —— ① 第一次请求：陈旧凭据 + 平台面 generic-400 ⇒ 刷新 + 重试 ⇒ 判死 ——
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	firstBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.GreaterOrEqual(t, resp.StatusCode, 400,
		"判死后无账号可换 ⇒ 客户端拿错误：%s", string(firstBody))
	auths := seenAuths()
	require.Equal(t, 2, tokenCallCount(),
		"恰两次刷新：预请求（槽未知）+ generic-400 闸门单飞一次（V4① 口径）")
	require.Equal(t, []string{"Bearer at-stale", "Bearer at-fresh"}, auths,
		"重试用的是刷新出来的新 at")

	// —— ② 落库事实：failed_at + failure_source='sdk' + 过期时刻已前进 ——
	got, err := repos.Accounts.GetAccount(ctx, bad.ID)
	require.NoError(t, err)
	require.NotNil(t, got.FailedAt, "判死必须落 failed_at")
	require.NotNil(t, got.FailureSource, "failure_source 必须落库")
	require.Equal(t, domain.FailureSourceSDK, *got.FailureSource,
		"平台面判死的来源是 sdk（不新增 failure_source 取值）")
	require.NotNil(t, got.LastError)
	require.Contains(t, *got.LastError, "bad_request", "last_error 带判死依据：%v", *got.LastError)
	ext, err := repos.AccountExts.GetAccountExt(ctx, bad.ID)
	require.NoError(t, err)
	require.NotNil(t, ext.CodexOAuthExpiresAt,
		"刷新回来的 expires_in 必须写回 codex_oauth_expires_at（管理面可读）")
	drift := time.Until(*ext.CodexOAuthExpiresAt)
	require.Greater(t, drift, 50*time.Minute, "expires_at 前进到刷新值（约 +1h）：%v", drift)
	require.Less(t, drift, 70*time.Minute, "expires_at 前进到刷新值（约 +1h）：%v", drift)
	require.Equal(t, "at-fresh", *ext.CodexOAuthToken, "轮转后的 at 已回写")

	// —— ③ 观测：判死 WARN 恰一条（trigger/credential_type/refresh_attempted）——
	records := warnLogRecords(t, logPath)
	var generic400 []map[string]any
	for _, r := range records {
		if r["trigger"] == "platform_generic_400" {
			generic400 = append(generic400, r)
		}
	}
	require.Len(t, generic400, 1, "判死路径恰一条 WARN：%v", records)
	warn := generic400[0]
	require.Equal(t, "siwc credential permanently revoked by platform generic 400", warn["msg"],
		"固定文案字面量")
	require.Equal(t, float64(bad.ID), warn["account_id"])
	require.Equal(t, "siwc", warn["credential_type"])
	require.Equal(t, true, warn["refresh_attempted"], "本次确实刷过（SDK 实测值）")
	require.Equal(t, false, warn["expiry_unknown"], "刷新带回真实 expiry ⇒ 槽未知=false")

	// —— ④ 调度摘除 + 重启等价（快照全量重建后仍摘除）——
	ri, ok := sched.Runtime(bad.ID)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status, "判死 ⇒ 快照摘除")
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	ri, ok = sched.Runtime(bad.ID)
	require.True(t, ok)
	require.Equal(t, domain.StatusDisabled, ri.Status, "快照重建后仍摘除（failed_at 是事实）")
	_, err = sched.Select(g.ID, domain.FormatOpenAIResponses, "gpt-4o")
	require.ErrorIs(t, err, api.ErrNoAvailable, "失效账号不可调度")

	// —— ⑤ 下一账号服务客户端 200 ——
	good, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "siwc-good", TemplateID: tpl.ID, MaxConcurrency: 4, Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, good.ID, []int64{g.ID}))
	exp := time.Now().Add(24 * time.Hour)
	_, err = repos.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{
		AccountID: good.ID, CredentialType: credential.TypeSIWC,
		CodexOAuthToken: new("at-good"), CodexOAuthRefreshToken: new("rt-good"),
		CodexOAuthExpiresAt: &exp, SIWCProfile: []byte(siwcProfile),
	})
	require.NoError(t, err)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	sel, err := sched.Select(g.ID, domain.FormatOpenAIResponses, "gpt-4o")
	require.NoError(t, err)
	require.Equal(t, good.ID, sel.AccountID, "失效账号不再被选中")
	sel.HandleOrDetached().Release()

	resp2 := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	secondBody, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	require.Equal(t, http.StatusOK, resp2.StatusCode, "下一账号服务客户端 200：%s", string(secondBody))
	require.Contains(t, string(secondBody), "resp_t6", "健康账号的正常响应")

	// —— ⑥ /recover 后可再选（管理面唯一恢复入口路径）——
	cur, err := repos.Accounts.GetAccount(ctx, bad.ID)
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.RecoverAccountCAS(ctx, bad.ID, cur.LifecycleRevision))
	recovered, err := repos.Accounts.GetAccount(ctx, bad.ID)
	require.NoError(t, err)
	require.Nil(t, recovered.FailedAt, "恢复清 failed_at")
	require.Nil(t, recovered.LastError, "恢复清 last_error")
	require.Nil(t, recovered.FailureSource, "恢复清 failure_source")
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)
	ri, ok = sched.Runtime(bad.ID)
	require.True(t, ok)
	require.Equal(t, domain.StatusActive, ri.Status, "恢复后快照 active")
}
