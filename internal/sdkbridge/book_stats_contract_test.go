// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"
)

// 统计口径漂移门禁。/ops/workers 的会话 worker 键是对外契约（openapi.yaml 的
// WorkerStatus.stats description 与 web locales 的 ops.stats.* 都按它渲染）。SDK 增删
// 一个计数器和本包漏改一个字段，在运行时表现为"前端少一格/多一格"，没有别的地方会红。
//
// 所以断言是**集合相等**（双向）：多一个键、少一个键都失败，迫使改动者显式决定。
func TestBookStatsKeysMatchSDK(t *testing.T) {
	book := newTestBook(newChanConvStore())
	var n atomic.Int64
	w := NewConversationWorker(book, nil, ConversationWorkerConfig{LocalRejects: n.Load})
	got := conversationStatsJSON(t, w)

	// 两个「进程级读口」键不是 SDK 结构体字段（计数所有权在 proxy 的转发面）：
	// conv_local_rejects（转换面本地拒绝）与 cap_count_tokens_unsupported
	// （`:countTokens` 的能力边界拒绝）。键表因此是 SDK 字段数 + 2。
	want := map[string]bool{"conv_local_rejects": true, "cap_count_tokens_unsupported": true}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[codexsdk.ConversationStats]()) {
		want["conv_"+snakeCase(f.Name)] = true
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[codexsdk.ShapeStats]()) {
		want["shape_"+snakeCase(f.Name)] = true
	}
	// 数字后缀前有下划线，不能直接用 snakeCase。
	fallback := map[string]string{
		"LocalOversize":  "local_oversize",
		"Peer1009":       "peer_1009",
		"Upgrade426":     "upgrade_426",
		"CooldownBypass": "cooldown_bypass",
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[codexsdk.WSFallbackStats]()) {
		require.Contains(t, fallback, f.Name)
		want["ws_fallback_"+fallback[f.Name]] = true
	}
	keys := map[string]bool{}
	for k := range got {
		keys[k] = true
	}
	require.Equal(t, want, keys)

	// 本地拒绝计数来自注入的读口（计数所有权仍在 proxy 的转发面）。
	before := got["conv_local_rejects"]
	n.Add(1)
	require.Equal(t, before+1, conversationStatsJSON(t, w)["conv_local_rejects"])

	// 能力边界键同构：注入的读口 +1 ⇒ 快照 +1（不是常量、不是漏接线）。
	var caps atomic.Int64
	w2 := NewConversationWorker(book, nil, ConversationWorkerConfig{
		LocalRejects: n.Load, CountTokensUnsupported: caps.Load,
	})
	require.Zero(t, conversationStatsJSON(t, w2)["cap_count_tokens_unsupported"])
	caps.Add(3)
	require.Equal(t, int64(3), conversationStatsJSON(t, w2)["cap_count_tokens_unsupported"],
		"cap_count_tokens_unsupported 必须读注入的读口（nil = 恒 0，非零 = 透传）")

	// nil 读口（未接线形态）恒 0，不得 panic。
	unwired := NewConversationWorker(book, nil, ConversationWorkerConfig{})
	require.Zero(t, conversationStatsJSON(t, unwired)["cap_count_tokens_unsupported"])
}

var snakeBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])|([A-Z]+)([A-Z][a-z])`)

// snakeCase Go 字段名 → json 蛇形键（WSUntrackedConnections → ws_untracked_connections）。
func snakeCase(s string) string {
	s = snakeBoundary.ReplaceAllString(s, "${1}${3}_${2}${4}")
	return strings.ToLower(s)
}

func conversationStatsJSON(t *testing.T, w *ConversationWorker) map[string]int64 {
	t.Helper()
	raw, err := json.Marshal(w.Stats())
	require.NoError(t, err)
	var got map[string]int64
	require.NoError(t, json.Unmarshal(raw, &got))
	return got
}

// 直接经 bridge 触发 SDK 决策，不经过 proxy：不能顺带增加转换拒绝、端点拒绝或回退计数。
func TestConversationWorkerSIWCShapeDeltas(t *testing.T) {
	keys := [...]string{
		"shape_siwc_tool_drops", "shape_siwc_harness_conversions",
		"shape_siwc_choice_rejects", "shape_siwc_search_rejects",
		"shape_siwc_agent_history_losses", "shape_siwc_shell_history_losses",
	}
	t.Run("zero_snapshot", func(t *testing.T) {
		raw, err := json.Marshal(ShapeStats{})
		require.NoError(t, err)
		var zero map[string]int64
		require.NoError(t, json.Unmarshal(raw, &zero))
		for _, key := range keys {
			require.Contains(t, zero, key)
			require.Zero(t, zero[key], key)
		}
	})

	const (
		agent  = `{"type":"agent_message","encrypted_content":"private"}`
		shell  = `{"type":"local_shell_call"}`
		search = `{"type":"tool_search_output","execution":"client","call_id":"c1","tools":[]}`
	)
	w := NewConversationWorker(newTestBook(newChanConvStore()), nil, ConversationWorkerConfig{})
	send := newPlatformBodySender(t, siwcTestCred())
	for _, tc := range []struct {
		name, fields string
		reject       bool
		want         [6]int64 // 与 keys 同序，复合损失可同时发生。
	}{
		{"tool_drops", `"tools":[{"type":"mcp"}]`, false, [6]int64{1, 0, 0, 0, 0, 0}},
		{"harness_conversions", `"input":[{"type":"additional_tools","tools":[{"type":"function","name":"f"}]}]`, false, [6]int64{0, 1, 0, 0, 0, 0}},
		{"choice_rejects", `"tools":[{"type":"mcp"}],"tool_choice":"required"`, true, [6]int64{0, 0, 1, 0, 0, 0}},
		{"search_rejects", `"input":[` + search + `]`, true, [6]int64{0, 0, 0, 1, 0, 0}},
		{"agent_marker", `"input":[` + agent + `]`, false, [6]int64{0, 1, 0, 0, 1, 0}},
		{"malformed_agents", `"input":[{"type":"agent_message"},{"type":"agent_message","content":[]}]`, false, [6]int64{0, 0, 0, 0, 1, 0}},
		{"orphan_shell", `"input":[` + shell + `]`, false, [6]int64{0, 0, 0, 0, 0, 1}},
		{"marker_and_shell", `"input":[` + agent + `,` + shell + `]`, false, [6]int64{0, 1, 0, 0, 1, 1}},
		{"marker_shell_search_reject", `"input":[` + agent + `,` + shell + `,` + search + `]`, true, [6]int64{0, 0, 0, 1, 0, 0}},
		{"native", `"tools":[{"type":"tool_search","execution":"client"}]`, false, [6]int64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := conversationStatsJSON(t, w)
			send(t, `{"model":"gpt-5","stream":true,`+tc.fields+`}`, tc.reject)
			after := conversationStatsJSON(t, w)
			check := func(key string, delta int64) {
				t.Helper()
				require.Contains(t, before, key)
				require.Contains(t, after, key)
				require.Equal(t, delta, after[key]-before[key], key)
			}
			for i, key := range keys {
				check(key, tc.want[i])
			}
			for _, key := range []string{
				"conv_local_rejects", "cap_count_tokens_unsupported",
				"ws_fallback_local_oversize", "ws_fallback_peer_1009",
				"ws_fallback_upgrade_426", "ws_fallback_cooldown_bypass",
			} {
				check(key, 0)
			}
		})
	}
}

func TestConversationWorkerWSFallbackDeltas(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var upgrades atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWebsocketUpgrade(r) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, transportHTTPCompletedEvent)
			return
		}
		switch upgrades.Add(1) {
		case 1:
			w.Header().Set("x-codex-websocket-max-message-bytes", "1")
		case 2, 3: // 读到请求帧后以 1009 关闭。
		default:
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		if _, _, err := c.Read(ctx); err == nil {
			_ = c.Close(websocket.StatusMessageTooBig, "")
		}
	}))
	defer srv.Close()
	client := codexsdk.NewHTTPClient(codexsdk.PAT("test"),
		codexsdk.WithTransport(newOfficialRewriteTransport(t, srv.URL)),
		codexsdk.WithResponsesTransport(codexsdk.TransportWS))
	defer client.CloseWSIdleConnections()
	id := testSlotIdentity("inst", "thread")
	worker := NewConversationWorker(newTestBook(newChanConvStore()), nil, ConversationWorkerConfig{})
	steps := []struct {
		key   string
		calls int64
	}{
		{"ws_fallback_local_oversize", 1},
		{"ws_fallback_peer_1009", 2},
		{"ws_fallback_upgrade_426", 1},
		{"ws_fallback_cooldown_bypass", 3},
	}
	for _, step := range steps {
		before := conversationStatsJSON(t, worker)
		for range step.calls {
			_, err := client.Responses(ctx, []byte(`{"model":"gpt-5.6","input":[]}`), id)
			require.NoError(t, err, step.key)
		}
		after := conversationStatsJSON(t, worker)
		for _, stat := range steps {
			require.Contains(t, before, stat.key)
			require.Contains(t, after, stat.key)
			var want int64
			if stat.key == step.key {
				want = step.calls
			}
			require.Equal(t, want, after[stat.key]-before[stat.key], "%s → %s", step.key, stat.key)
		}
	}
	require.Equal(t, int64(4), upgrades.Load(), "冷却期间不再握手")
}

// TestOpsWorkerStatsExactKeys 把 `/ops/workers` 的**键清单写成字面量**（53 条）。
//
// TestBookStatsKeysMatchSDK 用 reflect 从 SDK 结构体推期望集，能抓"SDK 加了字段而
// 我们没跟"；但它抓不到"json tag 被改名"这类漂移——那两边会一起变。这一条是**冻结
// 快照**：key 名就是对外契约（openapi.yaml + web locales + 运维看板），改动必须是有
// 意识的破坏性变更，而不是重构的副作用。
func TestOpsWorkerStatsExactKeys(t *testing.T) {
	book := newTestBook(newChanConvStore())
	w := NewConversationWorker(book, nil, ConversationWorkerConfig{})
	got := conversationStatsJSON(t, w)

	want := []string{
		"cap_count_tokens_unsupported",
		"conv_advance_failures",
		"conv_advances",
		"conv_breaker_opens",
		"conv_breaker_rejects",
		"conv_conversation_cache_hits",
		"conv_conversation_cache_misses",
		"conv_conversation_entries",
		"conv_load_failures",
		"conv_loads",
		"conv_local_rejects",
		"conv_one_shot_identities",
		"conv_open_failures",
		"conv_opens",
		"conv_queue_drops",
		"conv_save_item_failures",
		"conv_save_turns_calls",
		"conv_save_turns_failures",
		"conv_sweep_deleted",
		"conv_sweep_nanos",
		"conv_sweeps",
		"conv_temporary_turns",
		"conv_turn_cache_hits",
		"conv_turn_cache_misses",
		"conv_turn_entries",
		"conv_turn_state_ignored",
		"conv_ws_incremental_injects",
		"conv_ws_late_turn_states",
		"conv_ws_local_temporary_turns",
		"conv_ws_untracked_connections",
		"shape_anonymous",
		"shape_dual_tool_sources",
		"shape_duplicate_keys",
		"shape_incremental_reinjects",
		"shape_non_string_instructions",
		"shape_partial_identity",
		"shape_prewarm_chained",
		"shape_prewarm_conn_failures",
		"shape_prewarm_redials",
		"shape_prewarm_rejections",
		"shape_prewarm_unchained",
		"shape_prewarms",
		"shape_siwc_agent_history_losses",
		"shape_siwc_choice_rejects",
		"shape_siwc_harness_conversions",
		"shape_siwc_search_rejects",
		"shape_siwc_shell_history_losses",
		"shape_siwc_tool_drops",
		"shape_unknown_models",
		"ws_fallback_cooldown_bypass",
		"ws_fallback_local_oversize",
		"ws_fallback_peer_1009",
		"ws_fallback_upgrade_426",
	}
	require.Len(t, got, 53)
	require.Equal(t, len(want), len(got), "键数变了：新增/删除统计必须同步 openapi 与 web locales")
	for _, k := range want {
		_, ok := got[k]
		require.True(t, ok, "缺少契约键 %q", k)
	}
}
