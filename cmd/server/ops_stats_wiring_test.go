// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"encoding/json"
	"go/ast"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/worker"
)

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
// 扁平键（conv_* 会话簿计数 + conv_local_rejects，shape_* 整形计数——清单见
// openapi.yaml WorkerStatus.stats）。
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
	for _, k := range []string{"conv_opens", "conv_conversation_cache_hits", "conv_queue_drops", "conv_save_turns_failures", "conv_local_rejects", "cap_count_tokens_unsupported", "shape_anonymous", "shape_unknown_models", "shape_incremental_reinjects", "shape_prewarms", "shape_prewarm_rejections"} {
		_, present := m[k]
		require.True(t, present, "codex-conversation stats must expose %q", k)
	}
	for k, v := range m {
		// 三个语义前缀（backlog-cleanup-2 §4 S2 新增 `cap_`）：conv_ = 会话簿/转换面
		// 本地拒绝，shape_ = 进程级整形，cap_ = 端点能力边界拒绝。新键必须落进这三族
		// 之一（否则前端 locale 表与 openapi 注释没有归属可写）。
		require.True(t, strings.HasPrefix(k, "conv_") || strings.HasPrefix(k, "shape_") || strings.HasPrefix(k, "cap_"),
			"unexpected key %q（前缀门：conv_ | shape_ | cap_）", k)
		_, isNum := v.(float64)
		require.True(t, isNum, "stats must be flat numbers, %q = %v", k, v)
	}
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
