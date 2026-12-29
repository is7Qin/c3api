// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"context"
	"encoding/json"
	"go/ast"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/discovery"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/worker"
)

// 只构造阶段 5，不启动任何 worker。两位不同用户各占满自己的门禁；等待位按
// max_inflight 从 512 压到 1，第二位不能排队。HTTP 排空入口必须已经能看到 503。
func TestAdmissionWiring(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{Auth: config.AuthConfig{JWTSecret: "test-only"}, Proxy: config.ProxyConfig{
			MaxInflight: 1, MaxWaiting: 512, ConcurrencyWaitTimeout: 2 * time.Second,
		}}
		a := proxy.NewAuth(nil, nil, nil, nil, false)
		p := newCodexFace(codexDeps{
			cfg: cfg, auth: a, rdb: rdb, src: "test", disco: &discovery.Discovery{},
			sched: &scheduler.Scheduler{}, latchStore: latch.NewLatchStore(), bps: &sdkbridge.BPS{},
			repos: &repository.Repository{Accounts: &repository.AccountRepo{}, AccountExts: &repository.AccountExtRepo{}},
		}).px
		request := func(id int64, raw string) *httptest.ResponseRecorder {
			meta := domain.KeyMeta{KeyID: id, UserID: id, GroupID: 1, UserMaxConc: 1,
				KeyStatus: domain.KeyStatusActive, UserStatus: domain.UserStatusActive, GroupEntitled: true}
			a.Upsert(raw, meta)
			level, ok := a.Acquire(meta)
			require.True(t, ok)
			t.Cleanup(func() { a.Release(meta, level) })
			r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			r.Header.Set("Authorization", "Bearer "+raw)
			w := httptest.NewRecorder()
			go p.HandleChat(w, r)
			synctest.Wait()
			return w
		}
		first := request(1, "ck-1")
		require.Equal(t, int64(1), p.Inflight(), "first request is parked by the production proxy")
		second := request(2, "ck-2")
		require.Equal(t, 429, second.Code)
		require.Equal(t, "1", second.Header().Get("Retry-After"))
		r := &appRuntime{
			px: p,
			shutdownHTTP: func(context.Context) {
				synctest.Wait()
				require.Equal(t, 503, first.Code)
				require.Zero(t, p.Inflight())
			},
			closeWS: p.CloseAllWS, waitInflight: func(context.Context) {}, tail: func(context.Context) {},
		}
		r.shutdown(t.Context())
	})
}

func TestAdmissionWiringOps(t *testing.T) {
	_, f := wiringParse(t, "wiring_run.go")
	var extras []string
	ast.Inspect(findFuncDecl(t, f, "buildRuntime"), func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || dottedExpr(call.Fun) != "buildOps" {
			return true
		}
		require.Len(t, call.Args, 3)
		providers, ok := call.Args[1].(*ast.CompositeLit)
		require.True(t, ok, "buildOps must receive the proxy stats providers")
		for _, elem := range providers.Elts {
			provider, ok := elem.(*ast.CallExpr)
			require.True(t, ok)
			require.Len(t, provider.Args, 1)
			require.Equal(t, "px", dottedExpr(provider.Args[0]))
			extras = append(extras, dottedExpr(provider.Fun))
		}
		return true
	})
	require.Equal(t, []string{"proxy.NewDispatchObserverStats", "proxy.NewAdmissionStats"}, extras)
}

// TestContBindWorkerSatisfiesStatsProvider 钉死 M3：cont-bind worker 必须实现
// handler.StatsProvider，从而被 statsProviders 纳入 /api/admin/ops/workers
// （否则启动期 Warn 且运维面缺 cont-bind）。
func TestContBindWorkerSatisfiesStatsProvider(t *testing.T) {
	w := proxy.NewContBindWorker(nil, nil, proxy.ContBindConfig{})

	_, ok := any(w).(handler.StatsProvider)
	require.True(t, ok, "cont-bind worker must implement handler.StatsProvider")

	providers := statsProviders([]worker.Worker{w}, nil)
	require.Len(t, providers, 1, "cont-bind must be admitted by statsProviders (no Warn branch)")
	require.Equal(t, "cont-bind", providers[0].Name())

	raw, err := json.Marshal(providers[0].Stats())
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	for _, k := range []string{"queued", "queue_cap", "bound", "dropped", "failed", "conflicts", "unattributed"} {
		_, present := m[k]
		require.True(t, present, "cont-bind stats must expose %q", k)
	}
}

// TestConversationWorkerSatisfiesStatsProvider codex-conversation worker 必须实现
// handler.StatsProvider 并被 statsProviders 纳入 /api/admin/ops/workers；stats 为
// 扁平数值（清单见 openapi.yaml WorkerStatus.stats）。
func TestConversationWorkerSatisfiesStatsProvider(t *testing.T) {
	// 真会话簿（miniredis）——装配断言不需要存储调用，但构造路径必须与生产同一个
	// （sdkbridge.NewBook），否则这个用例无法证明 main 那条线装得上。
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })
	book := sdkbridge.NewBook(rdb)
	w := sdkbridge.NewConversationWorker(book, nil, sdkbridge.ConversationWorkerConfig{})

	providers := statsProviders([]worker.Worker{w}, nil)
	require.Len(t, providers, 1, "codex-conversation must be admitted by statsProviders (no Warn branch)")
	require.Equal(t, "codex-conversation", providers[0].Name())

	raw, err := json.Marshal(providers[0].Stats())
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	for _, k := range []string{
		"conv_opens", "conv_conversation_cache_hits", "conv_queue_drops", "conv_save_turns_failures",
		"conv_local_rejects", "cap_count_tokens_unsupported", "shape_anonymous", "shape_unknown_models",
		"shape_incremental_reinjects", "shape_prewarms", "shape_prewarm_rejections",
		"shape_siwc_tool_drops", "shape_siwc_harness_conversions", "shape_siwc_choice_rejects",
		"shape_siwc_search_rejects", "shape_siwc_agent_history_losses", "shape_siwc_shell_history_losses",
		"ws_fallback_local_oversize", "ws_fallback_peer_1009", "ws_fallback_upgrade_426", "ws_fallback_cooldown_bypass",
	} {
		_, present := m[k]
		require.True(t, present, "codex-conversation stats must expose %q", k)
	}
	for k, v := range m {
		require.True(t, strings.HasPrefix(k, "conv_") || strings.HasPrefix(k, "shape_") ||
			strings.HasPrefix(k, "cap_") || strings.HasPrefix(k, "ws_fallback_"),
			"unexpected key %q（前缀门：conv_ | shape_ | cap_ | ws_fallback_）", k)
		_, isNum := v.(float64)
		require.True(t, isNum, "stats must be flat numbers, %q = %v", k, v)
	}
}

// The worker counters are process-wide; per-dispatch samples require the cached client hook too.
func TestCodexWSFallbackWiring(t *testing.T) {
	_, file := wiringParse(t, "wiring_codex.go")
	calls := 0
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isPkgCall(call, "sdkbridge", "NewCodex") {
			return true
		}
		calls++
		opts, ok := call.Args[len(call.Args)-1].(*ast.CompositeLit)
		require.True(t, ok && isPkgTypeLit(opts, "sdkbridge", "Options"))
		require.True(t, isPkgSelector(litValue(opts, "WSFallbackObserver"), "proxy", "CaptureCodexWSFallback"),
			"NewCodex must wire WSFallbackObserver to proxy.CaptureCodexWSFallback")
		return false
	})
	require.Equal(t, 1, calls)
}

// TestCountTokensCapabilityKeyWiredToProxy S2 接线门（spec backlog-cleanup-2 §4 S2.4）：
// `cap_count_tokens_unsupported` 的**读口是 proxy 的进程级计数器**（
// `proxy.GeminiCountTokensUnsupported`），组合根必须把它注入 worker——否则键永远是
// 常量 0，运维面看不到 `:countTokens` 的 fail-closed。
//
// 三段断言（组合起来等价于「fail-closed 一次 ⇒ /ops/workers 该键 +1」）：
//  1. 功能面：注入 proxy 读口后，`Stats()` 的值**等于**读口当前值（不是 0、不是常量）；
//  2. 计数面：读口本身在 fail-closed 时 +1（由 `internal/proxy` 的
//     `TestGeminiCountTokensUnsupportedAccessorReadable` 与 A5 用例钉住，此处不重复
//     造 proxy 夹具）；
//  3. 接线面：AST 门钉死 `cmd/server/wiring_codex.go` 真的把
//     `proxy.GeminiCountTokensUnsupported` 传进 `ConversationWorkerConfig`。
func TestCountTokensCapabilityKeyWiredToProxy(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = rdb.Close() })

	// 与生产同一条构造线（sdkbridge.NewBook + 同一个读口）。
	w := sdkbridge.NewConversationWorker(sdkbridge.NewBook(rdb), nil, sdkbridge.ConversationWorkerConfig{
		LocalRejects:           proxy.ConvLocalRejects,
		CountTokensUnsupported: proxy.GeminiCountTokensUnsupported,
	})
	providers := statsProviders([]worker.Worker{w}, nil)
	require.Len(t, providers, 1)

	raw, err := json.Marshal(providers[0].Stats())
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	got, present := m["cap_count_tokens_unsupported"]
	require.True(t, present, "stats 必须暴露 cap_count_tokens_unsupported（openapi/locale 都按它渲染）")
	require.Equal(t, float64(proxy.GeminiCountTokensUnsupported()), got,
		"键值必须来自 proxy 读口（恒 0 = 没接线）")

	// 接线面（AST 门）：`wiring_codex.go` 的 ConversationWorkerConfig 里必须有
	// `CountTokensUnsupported: proxy.GeminiCountTokensUnsupported`。
	_, pkg := wiringParse(t, "wiring_codex.go")
	wired := false
	ast.Inspect(pkg, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if se, ok := cl.Type.(*ast.SelectorExpr); !ok || se.Sel.Name != "ConversationWorkerConfig" {
			return true
		}
		for _, e := range cl.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k, ok := kv.Key.(*ast.Ident)
			if !ok || k.Name != "CountTokensUnsupported" {
				continue
			}
			if v, ok := kv.Value.(*ast.SelectorExpr); ok && v.Sel.Name == "GeminiCountTokensUnsupported" {
				wired = true
			}
		}
		return true
	})
	require.True(t, wired,
		"wiring_codex.go 必须把 proxy.GeminiCountTokensUnsupported 注入 ConversationWorkerConfig"+
			"（否则 /ops/workers 的 cap_count_tokens_unsupported 恒 0）")
}
