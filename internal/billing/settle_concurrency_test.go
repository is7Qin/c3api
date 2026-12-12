// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// settle_concurrency_test.go spec §13-P3「TestSettleConcurrencyWithinPool」落地
// （fix-round2 AX6-1）：三车道结算的在飞语句数上界 = K（settleParallelism）。
//
// 结构事实（K7 冻结形状）：`consumeBatchFiltered` 里 balance → fefo → org 三个
// **串行 phase**，每个 phase 内 K 个桶 goroutine 并行、WaitGroup 全量收敛后才进
// 下一个 phase。所以任意时刻在飞结算语句 ≤ K；「四车道并发」在 K7 修订后不再是
// 四路并行（org 是第三个 phase，零新并发），本门的判据是 phase × 桶池的乘积上界。
//
// 判据不是「睡一会儿看计数器」：包装器在每波（= 一个 phase 的 K 个桶）凑齐 K 个
// 调用后放行，把「并发上界」变成确定性的屏障事实——某天有人把 org 车道改成
// 独立 drain 循环 / 给某车道再起一组 goroutine，本门立刻红（而不是靠调度运气）。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// inflightProbeStore 包住 fakeLedgerStore：统计在飞结算调用数，并用分波屏障
// （每波恰 K 个）把并发上界钉成确定事实。
type inflightProbeStore struct {
	*fakeLedgerStore

	mu       sync.Mutex
	inFlight int
	max      int
	arrived  int
	calls    int
	waves    int
	gate     chan struct{}
}

func newInflightProbeStore(base *fakeLedgerStore) *inflightProbeStore {
	return &inflightProbeStore{fakeLedgerStore: base, gate: make(chan struct{})}
}

// enter 记录在飞数；本波第 K 个调用放行整波并开下一道门，其余调用等门。
func (s *inflightProbeStore) enter() {
	s.mu.Lock()
	s.inFlight++
	if s.inFlight > s.max {
		s.max = s.inFlight
	}
	s.calls++
	s.arrived++
	if s.arrived == settleParallelism {
		s.arrived = 0
		s.waves++
		old := s.gate
		s.gate = make(chan struct{})
		close(old)
		s.mu.Unlock()
		return
	}
	gate := s.gate
	s.mu.Unlock()
	<-gate
}

func (s *inflightProbeStore) leave() {
	s.mu.Lock()
	s.inFlight--
	s.mu.Unlock()
}

func (s *inflightProbeStore) snapshot() (max, waves, calls, inFlight int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.max, s.waves, s.calls, s.inFlight
}

func (s *inflightProbeStore) SettleBalanceBatch(ctx context.Context, limit, k, bucket int) (domain.SettlementSummary, error) {
	s.enter()
	defer s.leave()
	return s.fakeLedgerStore.SettleBalanceBatch(ctx, limit, k, bucket)
}

func (s *inflightProbeStore) SettleFefoBatch(ctx context.Context, limit, k, bucket int) (domain.SettlementSummary, error) {
	s.enter()
	defer s.leave()
	return s.fakeLedgerStore.SettleFefoBatch(ctx, limit, k, bucket)
}

func (s *inflightProbeStore) SettleOrgBatch(ctx context.Context, limit, k, bucket int) (domain.OrgSettlementSummary, error) {
	s.enter()
	defer s.leave()
	return s.fakeLedgerStore.SettleOrgBatch(ctx, limit, k, bucket)
}

// TestSettleConcurrencyWithinPool 在飞结算语句数上界 = settleParallelism（K）。
func TestSettleConcurrencyWithinPool(t *testing.T) {
	const (
		userID = int64(11)
		orgID  = int64(7)
	)
	ctx := context.Background()
	probe := newInflightProbeStore(newFakeLedgerStore())

	// 资金域非空 ⇒ org phase 真的会跑（三个 phase 各一波 K 个结算调用）。
	bal := NewBalances(fakeBalLoader{
		m:   map[int64]int64{userID: 1000},
		ow:  map[int64]int64{orgID: 0},
		ofm: []domain.OrgFundMember{{OrgID: orgID, UserID: userID, UseOrgBalance: true}},
		om:  map[int64][]domain.OrgMembership{userID: {{OrgID: orgID, OrgActive: true}}},
	}, nil)
	require.NoError(t, bal.Reload(ctx))
	require.NoError(t, bal.ReloadMultipliers(ctx))
	require.NoError(t, bal.ReloadOrgFunds(ctx))
	require.True(t, bal.HasOrgFunds(), "前置：org phase 必须开")

	f := NewFlusher(FlushConfig{
		FlushInterval:          time.Hour,
		BalanceRefreshInterval: time.Hour,
	}, probe, bal, nil, nil)

	var failedB, failedF, failedO [settleParallelism]bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.consumeBatchFiltered(ctx, &failedB, &failedF, &failedO)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "结算周期未在 watchdog 内完成：屏障未凑齐 K 个 → 并发形状与假设不符")
	}

	max, waves, calls, inFlight := probe.snapshot()
	require.Zero(t, inFlight, "周期结束后不得有在飞结算语句")
	require.Equal(t, 3, waves,
		"三车道 = 三个串行 phase（每 phase 一波、恰 K 个桶调用同时进入）")
	require.Equal(t, 3*settleParallelism, calls,
		"三车道 × K 桶 = 3K 次结算语句调用")
	require.Equal(t, settleParallelism, max,
		"在飞结算语句数必须恰为 K（每 phase K 桶并行且 phase 间串行）")
	require.LessOrEqual(t, max, settleParallelism,
		"在飞结算语句数上界 = settleParallelism（K=4）；超过即新增了并发面（K7 冻结形状被打破）")
}
