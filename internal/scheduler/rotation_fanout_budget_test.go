// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// spec credential-rotation-propagation §N1 / V11：轮转触发的**组重载扇出预算**。
//
// 生产频率：5000 账号 / 小时级令牌寿命 ≈ 1.4 次轮转/秒。每一次轮转都会广播一次
// 组变更，接收端做一次组重载（组大小 = 该组账号数）并重新编译。本用例记录
// "单账号单组、1000 次轮转"的总耗时与编译触发次数，作为 R6 的预算基线——超过
// 阈值才需要考虑账号粒度叶替换（spec §3 备选 ii）。
//
// 这里不是"性能断言"（机器相关，CI 无 GOMAXPROCS 保证），而是把**成本口径**钉成
// 可重复的观测：每次轮转都必须真的发生一次组重载 + 一次发布（否则"轮转传播"只是
// 日志），并把耗时与次数打进 -v 输出，由实现报告记录数值。
func TestRotationFanoutBudget(t *testing.T) {
	const rotations = 1000

	s, m, _ := oauthRotationFixture(t, "at-0", "rt-0")
	// 组级重载的接收端入口（与 dispatcher 的 Accounts(gids,false) → InvalidateGroups
	// 同一个方法）；单账号单组：组内账号数 = 1，是扇出的下界。
	ids := []int64{10}

	publishes := 0
	prevView := s.View()
	// 两段分开计时：**组重载段**（LoadGroupAccounts → 折叠成新视图）与**编译段**
	// （RoutingCompiler.Compile → 发布新计划）。它们的预算口径不同：组重载随组大小
	// 线性增长（生产组 ~60 账号量级，见 BenchmarkInvalidateGroupsStage/M1_A60），
	// 编译段随账号/模型规模增长，单账号组是下界。
	var reloadElapsed, compileElapsed time.Duration
	start := time.Now()
	for i := 1; i <= rotations; i++ {
		// SDK 自刷新落库后的形态：K 中性、只换令牌（AT/RT 都变）。
		rotateTokenKNeutral(m, fmt.Sprintf("at-%d", i), fmt.Sprintf("rt-%d", i))
		tReload := time.Now()
		s.InvalidateGroups(ids)
		tCompile := time.Now()
		// 生产上编译由 RequestCompile 触发的编译车道异步执行；这里同步执行
		// （与既有 plan_staleness 用例同款的确定性做法），成本口径不变。
		s.compileOnce()
		tDone := time.Now()
		reloadElapsed += tCompile.Sub(tReload)
		compileElapsed += tDone.Sub(tCompile)
		if cur := s.View(); cur != prevView {
			publishes++
			prevView = cur
		}
	}
	elapsed := time.Since(start)

	require.Equal(t, rotations, publishes,
		"每次 K 中性轮转都必须换叶并发布新视图（否则载荷摘要/叶子复用判据失效）")
	leaf, ok := s.View().Account(1)
	require.True(t, ok)
	require.Equal(t, fmt.Sprintf("at-%d", rotations), derefString(leaf.static.Load().acc.Ext.CodexOAuthToken),
		"最后一次轮转的令牌必须在快照里")

	perRotation := elapsed / rotations
	t.Logf("V11 扇出预算：%d 次轮转（单账号/单组）总耗时 %s，平均 %s/次，编译发布 %d 次（每次轮转一次）",
		rotations, elapsed, perRotation, publishes)
	t.Logf("V11 段口径（两行）：组重载段 %s/组（组内 1 账号，下界）| 编译段 %s/次",
		reloadElapsed/rotations, compileElapsed/rotations)
	t.Logf("V11 频率对照：5000 账号/小时级寿命 ≈ 1.4 次/s ⇒ 每秒扇出成本 ≈ %.2fms",
		float64(perRotation.Microseconds())/1000*1.4)
}
