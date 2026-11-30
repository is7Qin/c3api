// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

// probe_rule_wiring_test.go 是**装配存在性**门禁。
//
// 为什么需要它：spec-probe-rules 的 worker（规则巡检）在实现阶段曾经**完全没接线** ——
// newProbeRuleWorker 只被它自己的测试调用，cmd/server 里一次都没有构造。
// 结果：用户能建规则、API 全部 2xx、界面上规则列表也正常，
// 但巡检一次都不会跑，而且没有任何报错或日志。
//
// 这类"漏装配"不会被任何行为测试抓到：包级测试都自带 worker 实例，
// 而组合根没有"应该有个 worker"的清单可对照。所以只能做**源码形状**门禁：
//
//	workerOrder 里必须有 probeRules 槽      （缺了 ⇒ assembleWorkers 不注册）
//	byName 里必须有 probeRules 赋值          （缺了 ⇒ assembleWorkers panic）
//	NewProbeRuleRunner 必须被调用            （缺了 ⇒ 槽和平赋值都不存在）
//
// 三条一起钉，删任何一个都必须红。

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProbeRuleWorkerIsWired 钉住规则巡检 worker 的装配形状。
func TestProbeRuleWorkerIsWired(t *testing.T) {
	// 1. 注册序里有这个槽（不可缺席：skipWhen 为 nil）。
	var slot *workerSlot
	for i := range workerOrder {
		if workerOrder[i].name == "probeRules" {
			slot = &workerOrder[i]
			break
		}
	}
	require.NotNil(t, slot, "workerOrder 必须含 probeRules 槽，否则规则巡检不会被注册")
	require.Nil(t, slot.skipWhen,
		"probeRules 不可缺席：规则表由 0007 建、RequiredVersion 已是 8（≥7），缺席只会是漏装配")

	// 2. 装配处真的给了值。用源码形状断言，因为 byName 是 buildRuntime 的局部变量，
	//    外部测试拿不到；而 parse 这个文件比反射更直接。
	src := readSrcFile(t, "wiring_run.go")
	require.Contains(t, src, `service.NewProbeRuleRunner(`,
		"wiring_run.go 必须调用 service.NewProbeRuleRunner（漏了 ⇒ 巡检永不启动）")
	require.Contains(t, src, `byName["probeRules"] = probeRules`,
		"必须把 runner 塞进 byName，否则 assembleWorkers 会因缺键 panic")

	// 3. 构造参数必须是 repos（store）与 bl.svc（prober）—— 写死这一对，
	//    避免有人换成 nil 让 worker 静默空转。
	idx := strings.Index(src, "service.NewProbeRuleRunner(")
	require.GreaterOrEqual(t, idx, 0)
	tail := src[idx:]
	require.Contains(t, tail[:strings.Index(tail, ")")],
		"repos, bl.svc",
		"NewProbeRuleRunner 的实参必须是 (repos, bl.svc)")

	// 接口满足性（Name/Start/Close）不需要额外断言：byName 的类型是
	// map[string]worker.Worker，给错类型是编译错误。
}
