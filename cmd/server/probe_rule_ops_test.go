// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// probe_rule_ops_test.go 是 A19 的**装配面**：规则巡检必须真的进
// `/api/admin/ops/workers`，且 stats 的九个计数键与 openapi 的字段清单一致。
//
// 为什么需要它（与 probe_rule_wiring_test.go 互补）：那条钉「worker 会被 Start」，
// 这条钉「worker 会出现在运维面」。两者缺一都是静默失效——巡检跑了但看不见，
// 或者看得见但没跑，运维都拿不到证据。ops 的入列是**类型断言**（statsProviders），
// 所以漏实现 Stats() 不会有编译错误，只会在启动期 Warn 一次然后从面板消失。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/handler"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/worker"
)

// TestOpsWorkersIncludesProbeRules 钉住「probeRules 在 ops 面板里且字段齐全」。
func TestOpsWorkersIncludesProbeRules(t *testing.T) {
	// ① 类型契约：ProbeRuleRunner 必须实现 handler.StatsProvider（缺了只会 Warn）。
	_, ok := any(&service.ProbeRuleRunner{}).(handler.StatsProvider)
	require.True(t, ok, "ProbeRuleRunner 必须实现 handler.StatsProvider，否则从 /ops/workers 消失")

	// ② 装配路径：ops 的入列来自 buildOps(plan)（plan 即 workerOrder 的装配结果），
	//    因此只要 probeRules 在 plan 里且实现 StatsProvider，它就必然入列。
	//    这里用**真实装配函数**跑一次最小 plan（不是手搓 providers）。
	plan := []workerEntry{{name: "probeRules", w: &service.ProbeRuleRunner{}}}
	providers := buildOps(plan, nil, nil)
	require.Len(t, providers, 1, "probeRules 必须被 statsProviders 纳入（不是被 Warn 丢掉）")
	require.Equal(t, "probeRules", providers[0].Name(), "运维面的名字必须稳定")

	// ③ 字段清单：九个计数键与 openapi WorkerStatus.stats 的 description 逐一对齐。
	raw, err := json.Marshal(providers[0].Stats())
	require.NoError(t, err)
	var stats map[string]any
	require.NoError(t, json.Unmarshal(raw, &stats))
	for _, key := range []string{
		"probed",
		"skipped_budget",
		"skipped_flight",
		"lock_missed",
		"local_unusable",
		"targets_corrupt",
		"labels_corrupt",
		"conditions_refreshed",
		"conditions_deleted",
	} {
		value, present := stats[key]
		require.True(t, present, "probeRules stats 必须暴露 %q（清单见 openapi WorkerStatus.stats）", key)
		require.IsType(t, float64(0), value, "计数必须是数值")
	}
	require.Len(t, stats, 9, "stats 恰好九个计数（新增字段必须同步 openapi 的字段清单）")
	// targets_corrupt 与 labels_corrupt 必须是**两个**键（spec §7 / 评审 I4）：
	// 复用一个位会让运维读到的数字混两种成因，而处置方式完全不同。
	require.Contains(t, stats, "targets_corrupt")
	require.Contains(t, stats, "labels_corrupt")

	// ④ 源码形状：ops 的入列必须是 plan 派生（buildOps），不得有人把它摘出来另走一条。
	src := readSrcFile(t, "wiring_run.go")
	require.Contains(t, src, "buildOps(plan",
		"ops 入列必须由 buildOps(plan) 派生——另起一条装配路径会让 probeRules 静默缺席")
}

// TestProbeRuleRunnerImplementsWorker 钉住 worker 三件套（Name/Start/Close）。
//
// 这层关系是编译期的（byName 是 map[string]worker.Worker），但仍显式断言一次：
// 将来若有人把 NewProbeRuleRunner 的返回类型改成自定义接口，编译错误会出现在
// 组合根（离根因很远），而这条断言会把问题钉在它自己身上。
func TestProbeRuleRunnerImplementsWorker(t *testing.T) {
	var _ worker.Worker = &service.ProbeRuleRunner{}
	require.Equal(t, "probeRules", (&service.ProbeRuleRunner{}).Name())
	require.True(t, strings.HasPrefix((&service.ProbeRuleRunner{}).Name(), "probe"),
		"worker 名进入注册序与 ops 键，改名就是运维语义变更")
}
