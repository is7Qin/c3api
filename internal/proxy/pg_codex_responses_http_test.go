// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
	"github.com/is7qin/c3api/internal/usage"
	"github.com/is7qin/c3api/pkg/aiclient"
)

// 真实 PG e2e（happy path——"真实凭据"= 凭据材料真实落库 account_ext，经
// LoadGroupsAccounts 快照 → Selection.Ext → AccountCredential 派生直供适配层；
// 上游为本地 mock SSE 面——真实上游不可控）：
//
//	先导出 PG 测试 DSN（见 pgtest 包文档）
//	  go test ./internal/proxy/ -run TestCodexResponsesHTTPBillingPG -v
//
// 独立 schema（c3api_test_t6）避共享库并发踩踏。断言面：SDK 合成体透传 +
// usage 顶层五计数计费落库（cost 500 毫分）+ cred 传递（Bearer pat-pg-1 直供
// 适配层）。

func TestCodexResponsesHTTPBillingPG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, time.Now()))
	require.NoError(t, repos.EnsureErrLogPartitioned(ctx, time.Now()))

	// 本地 mock 上游（SDK HTTP 面——/v1/responses SSE 流）
	up, upc := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespItemEv, t6RespDone}})
	defer up.Close()

	// 落库数据：codex-pat 模板 + 组 + 账号 + account_ext（PAT 凭据 + 伪装身份
	// 四元组持久化——断言面：HTTP 面注入 client_metadata）
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "codex-tpl", BaseURL: "",
		CredentialType:   credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses},
		Models:           []string{"gpt-4o"},
		ModelMapping:     domain.ModelMapping{},
	})
	require.NoError(t, err)
	g, err := repos.Groups.CreateGroup(ctx, &domain.Group{Name: "g", Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	acc, err := repos.Accounts.CreateAccount(ctx, &domain.Account{
		Name: "codex-acc", TemplateID: tpl.ID, MaxConcurrency: 4, Enabled: true,
	})
	require.NoError(t, err)
	require.NoError(t, repos.Accounts.SetAccountGroups(ctx, acc.ID, []int64{g.ID}))
	_, err = repos.AccountExts.UpsertAccountExt(ctx, &domain.AccountExt{
		AccountID: acc.ID, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-pg-1"),
		CodexIdentity: &domain.CodexIdentity{InstallationID: "inst-pg-1"},
	})
	require.NoError(t, err)

	// 调度器接真实 loader（快照含 Ext eager-load；请求期零 DB）
	re := rule.New(rule.Config{}, repos.Rules, nil, nil, nil)
	// 出口池：调度器快照与 codex 适配层用**同一个**（M3 起 codex 客户端的
	// transport 取自 sel.Egress.HTTP().Transport，两者不同源就等于没接线——
	// 请求会绕过测试替身直接打真实 codex 端点）。
	egPool := testEgressPool(newProxyOfficialRewriteTransport(up.URL))
	sched := scheduler.New(scheduler.Config{SyncInterval: time.Hour, Egress: egPool}, repos.Groups, re, nil, nil, nil, nil)
	require.NoError(t, sched.InvalidateAllSync())
	publishTestRoutes(t, sched)

	auth := NewAuth(noopKeyLoader{keys: map[string]domain.KeyMeta{
		"ck-1": activeKey(1, 1, g.ID),
	}}, noopUserLoader{}, nil, nil, true)
	require.NoError(t, auth.Reload(context.Background()))

	// 计费钩子：价格快照 + 余额快照；单写点：billable 行经 rec → repos.Usages
	// 直落 usage_logs（无 flusher 分流）。
	bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 1_000_000}}, nil)
	require.NoError(t, bal.Reload(ctx), "余额快照加载")
	rec := usage.New(usage.UsageConfig{
		BatchSize: 100, FlushInterval: time.Hour,
		QuotaFlushInterval: time.Hour,
	}, repos.Usages, nil)
	t.Cleanup(func() { _ = rec.Close(context.Background()) })
	hc := &http.Client{Transport: http.DefaultTransport}
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
	})
	codex := sdkbridge.NewCodex(nil, egPool, nil, sdkbridge.RotationDeps{})
	p := New(Config{
		MaxBodySize: 1 << 20, FailoverAttempts: 2,
		UpstreamTimeout:       5 * time.Second,
		UpstreamStreamTimeout: 30 * time.Second,
		UsageCapture:          true,
		BillingCapture:        true,
	}, sched, rec, clients, auth, nil, &BillingHooks{
		Resolver: &fakePriceLookup{entries: map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()}, variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()}},
		Balances: bal,
	}, nil, Deps{Codex: codex})
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	// 一次完整非流式 resp 请求（真实凭据链路）
	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi"}`)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	want := `{"id":"resp_t6","object":"response","status":"completed","output":[` + t6RespItem + `],"usage":` + t6RespUsage + `}`
	require.Equal(t, want, string(b), "合成体透传（真实凭据 e2e）")
	require.Equal(t, "Bearer pat-pg-1", upc.auth(0), "PAT 凭据落库 → 派生直供适配层")
	require.Equal(t, "gpt-4o", gjson.GetBytes(upc.body(0), "model").String(), "未映射 → 模型不改写")
	if !gjson.GetBytes(upc.body(0), "stream").Bool() {
		t.Fatalf("非流式 wire 必须 stream:true（SDK 注入）, body = %s", upc.body(0))
	}

	// 伪装身份注入——上游收到 client_metadata：installation_id 取落库 ext
	//（账号级稳定项）；session 是**持久**会话、thread 是当前线程（两个 UUIDv7，
	// window={thread}:0）；turn_id UUIDv7（SDK 自动）
	cm := gjson.GetBytes(upc.body(0), "client_metadata")
	require.Equal(t, "inst-pg-1", cm.Get("x-codex-installation-id").String(), "installation_id（ext）注入")
	sessID := cm.Get("session_id").String()
	threadID := cm.Get("thread_id").String()
	require.True(t, isUUIDv7(sessID), "session_id = 槽位持久会话（UUIDv7）")
	require.True(t, isUUIDv7(threadID), "thread_id = 当前线程（UUIDv7）")
	require.NotEqual(t, sessID, threadID, "session 与 thread 是两个身份")
	require.Equal(t, threadID+":0", cm.Get("x-codex-window-id").String(), "window={thread}:0")
	require.True(t, isUUIDv7(cm.Get("turn_id").String()), "turn_id UUIDv7 格式（SDK 自动生成）")

	// rec 排空（InsertBatch 落库）后断言 usage_logs 行——合成体顶层 usage
	// 五计数 + cost（10×1e7+20×2e7 = 500 毫分；cache 价 nil → cache 分量 0 成本）
	require.NoError(t, rec.Close(ctx))
	var (
		it, ot, tt, cr, cc, cost int64
		format, et, model        string
	)
	err = db.QueryRowContext(ctx, `SELECT input_tokens, output_tokens, total_tokens,
		cache_read_tokens, cache_creation_tokens, cost, format, error_type, model
		FROM usage_logs WHERE format = 'openai-responses' ORDER BY id DESC LIMIT 1`).
		Scan(&it, &ot, &tt, &cr, &cc, &cost, &format, &et, &model)
	require.NoError(t, err, "usage_logs 必须有 resp 计费行")
	require.Equal(t, int64(4), it, "input_tokens（合成体顶层 usage 提取；可计费输入 = 10 − cached 2 − cache_write 4，spec 2026-08-25 + P0-2 归一）")
	require.Equal(t, int64(20), ot, "output_tokens")
	require.Equal(t, int64(30), tt, "total_tokens")
	require.Equal(t, int64(2), cr, "cache_read_tokens")
	require.Equal(t, int64(4), cc, "cache_write_tokens")
	require.Equal(t, int64(440), cost, "it'=4：4×1e7+20×2e7 每 M 毫分 = 440（cr/cc 不再按 InputPerM 重复计费）")
	require.Equal(t, "openai-responses", format)
	require.Equal(t, "none", et)
	require.Equal(t, "gpt-4o", model)
}
