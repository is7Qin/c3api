// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// batch_controller_test.go 自适应批控策略单测（纯内存零 DB）：safe_batch =
// 时间预算 / 实测每行成本 的轨迹锁定——满批门控倍增 / 超时立即减半（唯一收缩
// 触发器）/ 他错保持 / 空批棘轮回归钉（v2）/ 锯齿轨迹（v2.1）。事故参照：固定
// 大批次在千万行脏可见性地图上单语句超 settleTimeout(10s) → 重试恒超时永久停摆
// （50000 批生产 stall）；v2 动机：空批/薄积压下「快」被误判健康 → 棘轮到 64k
// 陈旧最大批；v2.1 修订（spec-adaptive-batch-v2 §八，压测机 150-270 行/s 实测）：
// d(L)=F+c·L 固定成本主导时 d(500)≈d(64000)，慢→减半是误归因、吞吐 ∝ L 崩溃
// → 慢成功保持（完成了真实工作），仅超时收缩。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_batchController_when_fresh_seedsFromSettleBatchLimit(t *testing.T) {
	require.Equal(t, settleBatchLimit, newBatchController().limit())
}

// ctrlStep 单次观测注入（时长 + 错误 + 是否满批 subscribed）。
type ctrlStep struct {
	d          time.Duration
	err        error
	subscribed bool
}

func Test_batchController_observe_policy(t *testing.T) {
	fast := time.Millisecond // d < budget/3 ≈ 2.67s：快
	slow := settleTimeBudget // d >= budget/3：慢 → 保持（v2.1：慢成功=真实工作）
	cases := []struct {
		name  string
		steps []ctrlStep
		want  int
	}{
		{
			name: "fast and full doubles until capped at maxBatchLimit",
			steps: []ctrlStep{
				{d: fast, subscribed: true}, {d: fast, subscribed: true},
				{d: fast, subscribed: true}, {d: fast, subscribed: true},
				{d: fast, subscribed: true}, {d: fast, subscribed: true}, // 已到顶：继续快+满批不再涨
			},
			want: maxBatchLimit,
		},
		{
			name: "slow holds regardless of subscription",
			steps: []ctrlStep{
				{d: slow, subscribed: true}, {d: slow, subscribed: true},
				{d: slow, subscribed: true}, {d: slow, subscribed: true},
				{d: slow, subscribed: true}, {d: slow, subscribed: true}, // 慢成功=完成了真实工作，恒保持
			},
			want: settleBatchLimit,
		},
		{
			name:  "slow holds even when not subscribed", // 慢保持不门控——固定成本主导时 d 与批规模无关
			steps: []ctrlStep{{d: slow}},
			want:  settleBatchLimit,
		},
		{
			name:  "deadline exceeded halves immediately regardless of duration and subscription",
			steps: []ctrlStep{{d: time.Nanosecond, err: context.DeadlineExceeded, subscribed: true}},
			want:  settleBatchLimit / 2,
		},
		{
			name:  "exact budget/3 boundary counts as slow and holds",
			steps: []ctrlStep{{d: settleTimeBudget / 3, subscribed: true}},
			want:  settleBatchLimit,
		},
		{
			name: "other non-nil error holds current value even when full",
			steps: []ctrlStep{
				{d: slow, err: errors.New("connection reset")},
				{d: slow, err: errors.New("connection reset"), subscribed: true},
			},
			want: settleBatchLimit,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newBatchController()
			for _, s := range tc.steps {
				c.observe(s.d, s.err, s.subscribed)
			}
			require.Equal(t, tc.want, c.limit())
		})
	}
}

// Test_batchController_fast_partial_never_ratchets v2 空批棘轮回归钉：
// 快但未满批 = 需求不足的伪健康信号，绝不倍增——64 轮 fast+partial 观测后 cur
// 恒为种子值（v1 缺陷：排空尾段空批 ~ms 完成 → 判健康 → 棘轮到 64k 陈旧最大批）。
func Test_batchController_fast_partial_never_ratchets(t *testing.T) {
	c := newBatchController()
	for range 64 {
		c.observe(time.Millisecond, nil, false)
		require.Equal(t, settleBatchLimit, c.limit())
	}
}

// Test_batchController_slow_holds_timeout_shrinks_sawtooth v2.1 锯齿轨迹钉（
// 替代 v2 震荡收敛钉——慢不再收缩，无 2-周期收敛语义）：快满批倍增至 cap →
// 超时一次减半（唯一收缩触发器）→ 快满批复倍增回 cap（第二次撞钳制）。确定性
// 轨迹断言，锁死「慢保持 + 超时收缩」的锯齿稳态。
func Test_batchController_slow_holds_timeout_shrinks_sawtooth(t *testing.T) {
	c := newBatchController()
	fast := time.Millisecond
	// 快满批 ×3 → cap
	for range 3 {
		c.observe(fast, nil, true)
	}
	require.Equal(t, maxBatchLimit, c.limit())
	// 超时一次 → 减半
	c.observe(time.Nanosecond, context.DeadlineExceeded, false)
	require.Equal(t, maxBatchLimit/2, c.limit())
	// 快满批 ×2 → 复倍增（第二次撞钳制）
	c.observe(fast, nil, true)
	require.Equal(t, maxBatchLimit, c.limit())
	c.observe(fast, nil, true)
	require.Equal(t, maxBatchLimit, c.limit())
}

// Test_batchController_lane_caps 三条车道的**独立封顶**（spec subscription-reports §4.4）：
//
//	用户余额车道 = 64000（既有行为，逐字不变）
//	org 车道     = 8000（K7）
//	FEFO 车道    = 8000（本切片新增：FEFO 语句每行成本高于余额车道，64000 行批的
//	               持锁时长会超过别的结算事务的 lock_timeout=5s）
//
// 同时钉住「构造器接线」：`NewFlusher` 必须把 `fefoCtl` 装成 FEFO 专用控制器——
// 只加常量但忘了换构造器，封顶就是空的（而单测 `newFefoBatchController()` 恒绿）。
func Test_batchController_lane_caps(t *testing.T) {
	// 常量本身（数值是采容量算术 + C-2 实测定的，改动需要 spec 级裁决）。
	require.Equal(t, 64000, maxBatchLimit)
	require.Equal(t, 8000, orgMaxBatchLimit)
	require.Equal(t, 8000, fefoMaxBatchLimit)

	balance, fefo, org := newBatchController(), newFefoBatchController(), newOrgBatchController()
	require.Equal(t, settleBatchLimit, balance.limit())
	require.Equal(t, settleBatchLimit, fefo.limit())
	require.Equal(t, settleBatchLimit, org.limit())
	require.Equal(t, maxBatchLimit, balance.max)
	require.Equal(t, fefoMaxBatchLimit, fefo.max)
	require.Equal(t, orgMaxBatchLimit, org.max)

	// FEFO：快且满批也不倍增（封顶 == 种子），超时减半仍然生效、clamp 保底不变。
	for i := 0; i < 8; i++ {
		fefo.observe(time.Millisecond, nil, true)
	}
	require.Equal(t, fefoMaxBatchLimit, fefo.limit(), "快+满批停在封顶（倍增路径对 FEFO 是 no-op）")
	fefo.observe(time.Nanosecond, context.DeadlineExceeded, true)
	require.Equal(t, settleBatchLimit/2, fefo.limit(), "超时减半从 8000 到 4000")
	for i := 0; i < 10; i++ {
		fefo.observe(time.Nanosecond, context.DeadlineExceeded, true)
	}
	require.Equal(t, minBatchLimit, fefo.limit(), "减半托底仍是 minBatchLimit=500")

	// 余额车道保持既有 [500,64000] 行为（本切片不改它）。
	for i := 0; i < 8; i++ {
		balance.observe(time.Millisecond, nil, true)
	}
	require.Equal(t, maxBatchLimit, balance.limit(), "余额车道仍能倍增到 64000")
}

// Test_newFlusher_wires_fefo_cap 接线门：四条控制器字段各自装对（`fefoCtl` 若退回
// `newBatchController()`，封顶 64000 会静默回来——那是本切片要消灭的生产形态）。
func Test_newFlusher_wires_fefo_cap(t *testing.T) {
	f := NewFlusher(FlushConfig{}, nil, nil, nil, nil)
	require.NotNil(t, f)
	require.Equal(t, maxBatchLimit, f.balanceCtl.max, "余额车道封顶 64000")
	require.Equal(t, fefoMaxBatchLimit, f.fefoCtl.max, "FEFO 车道封顶 8000（独立构造器）")
	require.Equal(t, orgMaxBatchLimit, f.orgCtl.max, "org 车道封顶 8000")
}
