// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// subscription_sweep_ops_wiring_test.go 是切片 E2（spec subscription-sweep §4.3 / E2-9）
// 的**装配 + 观测契约**门：订阅 sweep worker 必须真的进 `/api/admin/ops/workers`，
// stats 的键与 openapi 的字段清单一致。
//
// 为什么需要它（照 temp_reclaim_ops_wiring_test.go 的形状）：ops 入列是**类型断言**
// （`statsProviders`），漏实现 `Stats()` 不会有编译错误——只会在启动期 Warn 一次然后
// 从面板消失。而 `subscriptionSweep` 是**不可缺席**槽（workerOrder 无 `skipWhen`），
// 装配链的两端（槽 / ops 入列 / 源码形状）都必须有红灯。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// sweepOpsFakeStore 装配门用的 fake 端口（只证明构造路径能装上——真实 SQL 在
// internal/repository 的 PG 用例与 service 的 sweep 用例里覆盖）。
type sweepOpsFakeStore struct{}

func (sweepOpsFakeStore) ListSweepActivationIDs(context.Context, time.Time, int) ([]int64, error) {
	return nil, nil
}
func (sweepOpsFakeStore) ListSweepRenewals(context.Context, time.Time, int, repository.SweepRenewalKey) ([]repository.SweepRenewalKey, error) {
	return nil, nil
}
func (sweepOpsFakeStore) ListSweepExpiryIDs(context.Context, time.Time, int) ([]int64, error) {
	return nil, nil
}
func (sweepOpsFakeStore) ListSweepAbandonedUserIDs(context.Context, time.Time, int) ([]int64, error) {
	return nil, nil
}
func (sweepOpsFakeStore) SubscriptionIssueLagSeconds(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (sweepOpsFakeStore) ReclaimBacklogRows(context.Context) (int64, error)       { return 0, nil }
func (sweepOpsFakeStore) RenewalPendingOrderCount(context.Context) (int64, error) { return 0, nil }
func (sweepOpsFakeStore) WalletCreditAgeSeconds(context.Context, time.Time) (int64, error) {
	return 0, nil
}
func (sweepOpsFakeStore) PruneSubscriptionEvents(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// TestOpsWorkersIncludesSubscriptionSweep 钉住「subscription-sweep 在 ops 面板里且字段齐全」。
func TestOpsWorkersIncludesSubscriptionSweep(t *testing.T) {
	// ① 类型契约：sweep worker 必须实现 handler.StatsProvider（缺了只会 Warn）。
	_, ok := any(&service.SubscriptionSweepWorker{}).(handler.StatsProvider)
	require.True(t, ok, "SubscriptionSweepWorker 必须实现 handler.StatsProvider，否则从 /ops/workers 消失")

	log, err := logx.New("error", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })

	// ② 装配路径：ops 的入列来自 buildOps(plan)（plan 即 workerOrder 的装配结果）。
	w := service.NewSubscriptionSweepWorker(nil, sweepOpsFakeStore{}, log)
	providers := buildOps([]workerEntry{{name: "subscriptionSweep", w: w}}, nil, log)
	require.Len(t, providers, 1, "subscriptionSweep 必须被 statsProviders 纳入（不是被 Warn 丢掉）")
	require.Equal(t, "subscription-sweep", providers[0].Name(), "运维面的名字必须稳定")

	// ③ 字段清单：JSON 键集合与 openapi WorkerStatus.stats 注释块逐一对齐。
	keys := []string{
		"runs", "failures", "renewed", "expired", "activated", "insufficient", "abandoned",
		"last_success_unix_ms", "issue_lag_seconds", "reclaim_backlog_rows",
		"renewal_pending_orders", "wallet_credit_age_seconds",
		// 切片 F（spec subscription-reports §4.3）：事件保留期清理的累计行数。
		"events_pruned",
	}
	raw, err := json.Marshal(providers[0].Stats())
	require.NoError(t, err)
	var stats map[string]any
	require.NoError(t, json.Unmarshal(raw, &stats))
	for _, key := range keys {
		_, present := stats[key]
		require.True(t, present, "subscription-sweep stats 必须暴露 %q（清单见 openapi WorkerStatus.stats）", key)
	}
	require.Len(t, stats, len(keys), "空状态恰好十三个计数（last_error 因 omitempty 缺席）")
	_, hasLastError := stats["last_error"]
	require.False(t, hasLastError, "空 LastError 不得出现 last_error 键")

	// last_error 非空时多出一个键（失败轮之后 /ops 上能看到最后错误文本）。
	rawErr, err := json.Marshal(service.SubscriptionSweepStats{LastError: "list sweep renewal ids: boom"})
	require.NoError(t, err)
	var statsWithErr map[string]any
	require.NoError(t, json.Unmarshal(rawErr, &statsWithErr))
	require.Len(t, statsWithErr, len(keys)+1, "LastError 非空时恰好十四键")
	require.Contains(t, statsWithErr, "last_error")

	// openapi 契约同步义务：字段清单注释块必须列出 subscription-sweep 与全部键名。
	rawContract, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	require.NoError(t, err, "读取 openapi 契约（WorkerStatus.stats 字段清单的唯一事实源）")
	block := workerStatsContractBlock(t, string(rawContract))
	require.Contains(t, block, "subscription-sweep", "openapi WorkerStatus.stats 字段清单必须列出 subscription-sweep")
	for _, key := range append(append([]string{}, keys...), "last_error") {
		require.Contains(t, block, key, "openapi 字段清单必须含 subscription-sweep 的键名 %q", key)
	}

	// ④ worker 三件套（Name/Start/Close）：零值也不得 panic。Start 在未配置时返回
	// 错误（不是启动一个空转循环），零值 Name/Stats/Close 保持安全。
	var _ worker.Worker = &service.SubscriptionSweepWorker{}
	require.Equal(t, "subscription-sweep", (&service.SubscriptionSweepWorker{}).Name())
	require.NotPanics(t, func() { _ = (&service.SubscriptionSweepWorker{}).Stats() })
	require.NoError(t, (&service.SubscriptionSweepWorker{}).Close(context.Background()))
	require.Error(t, (&service.SubscriptionSweepWorker{}).Start(context.Background()),
		"未配置的零值 worker 必须拒绝启动（空转循环会让 /ops 撒谎）")

	// ⑤ 源码形状：ops 入列必须由 buildOps(plan) 派生，且 byName 对不可缺席槽
	//    必须**无条件**赋值（写成 if 守卫会让漏装配落到「必需 worker 缺席」的
	//    配置方向错误上去）。
	src := readSrcFile(t, "wiring_run.go")
	require.Contains(t, src, "buildOps(plan",
		"ops 入列必须由 buildOps(plan) 派生——另起一条装配路径会让 subscriptionSweep 静默缺席")
	require.Contains(t, src, `byName["subscriptionSweep"] = subscriptionSweep`,
		"不可缺席槽必须无条件赋值 byName")
	require.NotContains(t, src, "if subscriptionSweep != nil {",
		"不可缺席槽不得用 if 守卫表达缺席（那会把装配 bug 引向配置方向）")
}
