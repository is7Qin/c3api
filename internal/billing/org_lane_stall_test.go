// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// org_lane_stall_test.go AX4：资金域「视图 nil（停摆）」与「视图已装载但无组织
// 记录（真空）」必须可区分——前者 org 车道整段跳过 ⇒ payer_kind='org' 行永不结算，
// 只有一次 WARN 是唯一信号；后者是正常未启用路径，必须静默（否则每次空转都刷屏）。

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOrgLaneStallWarnsOnce(t *testing.T) {
	ctx := context.Background()

	// ① nil 视图（从未成功装载）：org 车道停摆，WARN 恰一次（连续两个周期只打一条）。
	logger, out := newTestLogger(t)
	bal := NewBalances(fakeBalLoader{}, logger)
	require.NoError(t, bal.Reload(ctx)) // 余额/倍率装载不动资金域
	require.False(t, bal.HasOrgFunds())
	require.False(t, bal.OrgFundViewLoaded(), "前置：资金域视图必须仍是 nil")
	f := NewFlusher(FlushConfig{
		FlushInterval:          time.Hour,
		BalanceRefreshInterval: time.Hour,
	}, newFakeLedgerStore(), bal, logger, nil)
	var failedB, failedF, failedO [settleParallelism]bool
	f.consumeBatchFiltered(ctx, &failedB, &failedF, &failedO)
	f.consumeBatchFiltered(ctx, &failedB, &failedF, &failedO)
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(data), "org settle lane stalled"),
		"nil 视图 = 停摆：WARN 必须打出来且只打一次（边沿门，不按周期刷屏）")

	// ② 真空（视图已装载、无任何组织记录）：未启用，正常路径 —— 不告警。
	logger2, out2 := newTestLogger(t)
	bal2 := NewBalances(fakeBalLoader{}, logger2)
	require.NoError(t, bal2.Reload(ctx))
	require.NoError(t, bal2.ReloadOrgFunds(ctx))
	require.True(t, bal2.OrgFundViewLoaded(), "装载成功后视图非 nil")
	require.False(t, bal2.HasOrgFunds(), "真空：没有组织记录")
	f2 := NewFlusher(FlushConfig{
		FlushInterval:          time.Hour,
		BalanceRefreshInterval: time.Hour,
	}, newFakeLedgerStore(), bal2, logger2, nil)
	f2.consumeBatchFiltered(ctx, &failedB, &failedF, &failedO)
	data2, err := os.ReadFile(out2)
	require.NoError(t, err)
	require.NotContains(t, string(data2), "org settle lane stalled",
		"真空（已装载 + 无组织记录）不是停摆：不得告警")
}
