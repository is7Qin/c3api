// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// temp_reclaim_ops_wiring_test.go 是切片 C（spec temp-grant-reclaim W5）的**装配 +
// 观测契约**门：孤儿授信回收 worker 必须真的进 `/api/admin/ops/workers`，且 stats
// 的八个键与 openapi 的字段清单一致。
//
// 为什么需要它（照 probe_rule_ops_test.go 的形状）：ops 的入列是**类型断言**
// （statsProviders），漏实现 Stats() 不会有编译错误——只会在启动期 Warn 一次然后
// 从面板消失；`temp-reclaim` 又是 billing 关闭时合法缺席的可选槽，装配链的两端
// （workerOrder 槽 / ops 入列）都是「漏了没红灯」的地方，所以行为门 + 源码形状门
// 都要有。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// opsFakeReclaimer 装配门用的 fake 回收端口（只证明构造路径能装上——真实 SQL 在
// internal/repository 的 PG 用例与 worker 单测里覆盖）。
type opsFakeReclaimer struct{}

func (opsFakeReclaimer) ReclaimExpiredTempBalances(context.Context, int) (int64, error) {
	return 0, nil
}

// workerStatsContractBlock 切出 openapi.yaml 的 WorkerStatus 段（含 stats 字段清单
// 注释块，到 SnapshotState 之前）——键名断言限定在这一段，不靠全文 Contains 碰巧命中。
func workerStatsContractBlock(t *testing.T, src string) string {
	t.Helper()
	start := strings.Index(src, "    WorkerStatus:")
	require.GreaterOrEqual(t, start, 0, "openapi.yaml 必须定义 WorkerStatus")
	end := strings.Index(src[start:], "    SnapshotState:")
	require.Greater(t, end, 0, "openapi.yaml 的 WorkerStatus 之后必须有 SnapshotState")
	return src[start : start+end]
}

// TestOpsWorkersIncludesTempReclaim 钉住「temp-reclaim 在 ops 面板里且字段齐全」。
func TestOpsWorkersIncludesTempReclaim(t *testing.T) {
	// ① 类型契约：TempReclaimWorker 必须实现 handler.StatsProvider（缺了只会 Warn）。
	_, ok := any(&billing.TempReclaimWorker{}).(handler.StatsProvider)
	require.True(t, ok, "TempReclaimWorker 必须实现 handler.StatsProvider，否则从 /ops/workers 消失")

	log, err := logx.New("error", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })

	// ② 装配路径：ops 的入列来自 buildOps(plan)（plan 即 workerOrder 的装配结果）。
	//    这里用**真实构造 + 真实装配函数**跑一次最小 plan（不是手搓 providers）：
	//    TempReclaimConfig{} 零值同时覆盖 `<=0 → 默认 10min/5000` 的回退。
	w := billing.NewTempReclaimWorker(billing.TempReclaimConfig{}, opsFakeReclaimer{}, log)
	providers := buildOps([]workerEntry{{name: "tempReclaim", w: w}}, nil, log)
	require.Len(t, providers, 1, "tempReclaim 必须被 statsProviders 纳入（不是被 Warn 丢掉）")
	require.Equal(t, "temp-reclaim", providers[0].Name(), "运维面的名字必须稳定")

	// ③ 字段清单：JSON 键集合与 openapi WorkerStatus.stats 注释块逐一对齐。
	emptyKeys := []string{
		"attempts",
		"succeeded",
		"consecutive_failures",
		"last_reclaimed",
		"total_reclaimed",
		"last_run_unix_ms",
		"last_success_unix_ms",
	}
	raw, err := json.Marshal(providers[0].Stats())
	require.NoError(t, err)
	var stats map[string]any
	require.NoError(t, json.Unmarshal(raw, &stats))
	for _, key := range emptyKeys {
		_, present := stats[key]
		require.True(t, present, "temp-reclaim stats 必须暴露 %q（清单见 openapi WorkerStatus.stats）", key)
	}
	require.Len(t, stats, 7, "空状态恰好七个计数（last_error 因 omitempty 缺席）")
	_, hasLastError := stats["last_error"]
	require.False(t, hasLastError, "空 LastError 不得出现 last_error 键")

	// last_error 非空时出现第八键（失败轮之后 /ops 上能看到最后错误文本）。
	rawErr, err := json.Marshal(billing.TempReclaimStats{LastError: "reclaim expired temp balances: boom"})
	require.NoError(t, err)
	var statsWithErr map[string]any
	require.NoError(t, json.Unmarshal(rawErr, &statsWithErr))
	require.Len(t, statsWithErr, 8, "LastError 非空时恰好八键")
	require.Contains(t, statsWithErr, "last_error")

	// openapi 契约同步义务：WorkerStatus.stats 的字段清单注释块必须列出 temp-reclaim
	// 与全部键名（消费方唯一依据；改 Stats() 字段必须同步它）。
	rawContract, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	require.NoError(t, err, "读取 openapi 契约（WorkerStatus.stats 字段清单的唯一事实源）")
	block := workerStatsContractBlock(t, string(rawContract))
	require.Contains(t, block, "temp-reclaim", "openapi WorkerStatus.stats 字段清单必须列出 temp-reclaim")
	for _, key := range append(append([]string{}, emptyKeys...), "last_error") {
		require.Contains(t, block, key, "openapi 字段清单必须含 temp-reclaim 的键名 %q", key)
	}

	// ④ worker 三件套（Name/Start/Close）：零值也不得 panic（构造求值即证）。
	var _ worker.Worker = &billing.TempReclaimWorker{}
	require.Equal(t, "temp-reclaim", (&billing.TempReclaimWorker{}).Name())

	// ⑤ 源码形状：ops 的入列必须是 plan 派生（buildOps），不得有人把它摘出来另走
	//    一条（另起一条装配路径会让 tempReclaim 静默缺席）。
	src := readSrcFile(t, "wiring_run.go")
	require.Contains(t, src, "buildOps(plan",
		"ops 入列必须由 buildOps(plan) 派生——另起一条装配路径会让 tempReclaim 静默缺席")
}
