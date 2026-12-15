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

// 真实 PG e2e（search 端点 happy path——"真实凭据" = 凭据材料真实落库
// account_ext，经 LoadGroupsAccounts 快照 → Selection.Ext → AccountCredential
// 派生直供适配层；上游为本地 mock——真实上游不可控）：
//
//	先导出 PG 测试 DSN（见 pgtest 包文档）
//	  go test ./internal/proxy/ -run TestSearchEndpointBillingPG -v
//
// 独立 schema（c3api_test_search）避共享库并发踩踏。断言面：SDK Search 透传
// （opaque 响应原样）+ 2xx 按次计费落库（format=openai-search + call_count=1
// + price_per_call_millis/cost = 内置种子价 domain.DefaultCodexSearchPricePerCall
// ——applyBilling search 分支）+ cred 传递（Bearer pat-pg-s 直供适配层）。

func TestSearchEndpointBillingPG(t *testing.T) {
	dsn := pgtest.Clone(t)
	ctx := context.Background()
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)
	require.NoError(t, repos.EnsureUsageLogPartitioned(ctx, time.Now()))
	require.NoError(t, repos.EnsureErrLogPartitioned(ctx, time.Now()))

	// 本地 mock 上游（固定 SDK 官方端点 https://chatgpt.com/backend-api/codex/alpha/search，test transport 仅 host 重写保留官方 path）
	up, upc := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
	defer up.Close()

	// 落库数据：codex-pat 模板 + 组 + 账号 + account_ext（PAT）
	// 模板必须声明 openai-search：HandleSearch 按 search 自己的路由桶选号。
	tpl, err := repos.Templates.CreateTemplate(ctx, &domain.Template{
		Name: "codex-tpl", BaseURL: "",
		CredentialType: credential.TypeCodexPAT,
		SupportedFormats: []domain.RequestFormat{
			domain.FormatOpenAIResponses, domain.FormatOpenAISearch,
		},
		Models:       []string{"gpt-4o"},
		ModelMapping: domain.ModelMapping{},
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
		AccountID: acc.ID, CredentialType: credential.TypeCodexPAT, CodexPATKey: new("pat-pg-s"),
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

	// 计费钩子：价格快照 + 按单元价快照 + 余额快照；单写点：billable 行经
	// rec → repos.Usages 直落 usage_logs（无 flusher 分流）。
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
		Resolver: &fakeFunctionPriceLookup{entries: map[string]*domain.PriceEntry{}},
		Balances: bal,
	}, nil, Deps{Codex: codex})
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	// 一次完整 search 请求（真实凭据链路：SDK Search 透传）
	resp := postSearch(t, srv, searchReqBody, "")
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "body=%s", string(b))
	require.Equal(t, searchRespRaw, string(b), "opaque 响应原样透传（真实凭据 e2e）")
	require.Equal(t, 1, upc.callsN())
	require.Equal(t, "/backend-api/codex/alpha/search", upc.path(0), "SDK Search 官方默认")
	require.Equal(t, "Bearer pat-pg-s", upc.auth(0), "PAT 凭据落库 → 派生直供适配层")
	require.Equal(t, searchReqBody, string(upc.body(0)), "请求体原样送达上游")

	// rec 排空（InsertBatch 落库）后断言 usage_logs 行——search
	// 按次计费（format=openai-search + call_count=1 + price_per_call_millis
	// 1000 默认兜底 + cost=1000）
	require.NoError(t, rec.Close(ctx))
	var (
		callCount, pricePerCall, cost int64
		format, et, model             string
	)
	err = db.QueryRowContext(ctx, `SELECT call_count, price_per_call_millis, cost, format, error_type, model
		FROM usage_logs WHERE format = 'openai-search' ORDER BY id DESC LIMIT 1`).
		Scan(&callCount, &pricePerCall, &cost, &format, &et, &model)
	require.NoError(t, err, "usage_logs 必须有 openai-search 计费行（COPY 落库）")
	require.Equal(t, int64(1), callCount, "call_count=1（按次计费）")
	require.Equal(t, domain.DefaultCodexSearchPricePerCall, pricePerCall,
		"price_per_call_millis = 内置种子价（$0.01/次，单位 1e-9 USD）")
	require.Equal(t, domain.DefaultCodexSearchPricePerCall, cost,
		"cost = 按次价 × call_count（非 0 计费断言）")
	require.Equal(t, "openai-search", format)
	require.Equal(t, "none", et)
	require.Equal(t, "gpt-4o", model)
}
