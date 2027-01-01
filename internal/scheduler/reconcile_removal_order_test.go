// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// TestReconcileStaleBatchPreservesNewEntry 旧批次不得删掉新配置的资源（永久用例）：
// 旧批次 A（账号全集里没有账号 2 ⇒ 点名 Delete(2)）在锁内取号后、锁外收尾被卡住；
// 新批次 B（账号 2 加回 ⇒ Retain(2)）取到更大的号、先应用，随后真实 Prepare 建出
// 账号 2 的新条目；A 恢复。
//
// 账号删除与出口可见性共享**同一个** gen 准入 ⇒ A 整体 no-op，新条目连指针都不变。
//
// 交错只用真实组件：真 ClientTable、真 Prepare、真 withPublisherLock 与账号运行时；
// 判据是资源指针，不是回调调用序，也没有任何 sleep。
func TestReconcileStaleBatchPreservesNewEntry(t *testing.T) {
	table := sdkbridge.NewClientTable()
	adapter := sdkbridge.NewCodex(nil, nil, table, sdkbridge.RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 2, PATKey: "pat"}

	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s := &Scheduler{publisher: &routingPublisher{}, cfg: Config{
		// A 的锁外收尾被卡住：批次已经拿到旧代号，但还没轮到应用。
		RetireThread:    func(int64, string) { close(entered); <-release },
		ClientResources: table,
	}}

	// 账号 2 的资源先存在（上一版配置建的），于是 A 的差分里会点名 Delete(2)。
	_, err := adapter.Prepare(cred)
	require.NoError(t, err)
	require.NotNil(t, table.Get(2))

	go func() {
		defer close(done)
		s.withPublisherLock(func(b *poolReclaim) {
			b.Threads = []identitypool.ThreadRetire{{AccountID: 1, ThreadKey: "old-thread"}}
			// A = 旧配置：账号全集为空（账号 2 已不在配置里）。
			cfg, ferr := s.accounts.fullLocked(nil, []*domain.Account{}, nil, s.clientAccounts())
			if ferr != nil {
				// 装配违例不可能出现在这条夹具上（账号未绑定出口）；真出现就点名，
				// 不能在非测试 goroutine 里 require（FailNow 只许测试 goroutine 调）。
				t.Errorf("fullLocked: %v", ferr)
				return
			}
			b.config = &cfg
		})
	}()
	<-entered // A 已取号，并卡在锁外收尾

	// B = 新配置（账号 2 加回）：取更大的号并先完成应用。
	s.withPublisherLock(func(b *poolReclaim) {
		cfg, err := s.accounts.fullLocked(nil, []*domain.Account{{ID: 2}}, nil, s.clientAccounts())
		require.NoError(t, err)
		b.config = &cfg
	})
	// 真实准备：账号 2 按新配置建出的条目就是"新配置的资源"。
	_, err = adapter.Prepare(cred)
	require.NoError(t, err)
	current := table.Get(2)
	require.NotNil(t, current)

	close(release)
	<-done

	require.Same(t, current, table.Get(2),
		"旧批次的账号缺失必须与新批次共享 gen 准入（不得删掉新配置的条目）")
}

func TestApplyBatchRemovalOverlappingPublication(t *testing.T) {
	for _, order := range []string{"after_held_read", "third_overtakes_second"} {
		t.Run(order, func(t *testing.T) {
			table := sdkbridge.NewClientTable()
			adapter := sdkbridge.NewCodex(nil, nil, table, sdkbridge.RotationDeps{})
			s := &Scheduler{publisher: &routingPublisher{}, cfg: Config{ClientResources: table}}
			// Inline the two halves of withPublisherLock so a paused lock-external
			// reclaim can be resumed at a precise point in the next publication.
			issue := func(all []*domain.Account, afterRead func()) *poolReclaim {
				b := s.newReclaim()
				s.publisher.mu.Lock()
				defer s.publisher.mu.Unlock()
				held := s.clientAccounts()
				if afterRead != nil {
					afterRead()
				}
				cfg, err := s.accounts.fullLocked(nil, all, nil, held)
				require.NoError(t, err)
				b.config = &cfg
				return b
			}
			first := issue([]*domain.Account{{ID: 7}}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			type result struct {
				status domain.ResourceApplyStatus
				err    error
				entry  any // opaque SDK entry
			}
			install, receipt, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			installed := make(chan result, 1)
			apply := first.apply
			first.apply = func(batch domain.ResourceBatch) domain.ResourceApplyStatus {
				select {
				case <-install:
				case <-ctx.Done():
					return domain.ResourceFailed
				}
				status := apply(batch)
				_, err := adapter.Prepare(&domain.AccountCredential{AccountID: 7, PATKey: "test"})
				installed <- result{status: status, err: err, entry: table.Get(7)}
				select {
				case <-receipt:
					return status
				case <-ctx.Done():
					return domain.ResourceFailed
				}
			}
			go func() {
				defer close(done)
				first.run()
			}()
			// Only the physical install and late Prepare can run while the
			// second publication holds mu. Its receipt needs that same lock.
			var late result
			resumeInstall := func() {
				close(install)
				select {
				case late = <-installed:
				case <-ctx.Done():
					t.Fatal("timed out installing the first batch")
				}
			}
			var second, third *poolReclaim
			if order == "after_held_read" {
				second = issue(nil, resumeInstall)
			} else {
				second, third = issue(nil, nil), issue(nil, nil)
				resumeInstall()
			}
			close(receipt)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("timed out acknowledging the first batch")
			}
			require.Equal(t, domain.ResourceInstalled, late.status)
			require.NoError(t, late.err)
			require.NotNil(t, late.entry)
			require.Same(t, late.entry, table.Get(7))
			third.run() // nil for after_held_read
			second.run()
			require.Empty(t, table.Accounts(), "a late resource must be removed by the winning batch")
			require.Empty(t, issue(nil, nil).config.batch.Directives, "completed removals must stop repeating")
		})
	}
}

// TestPoolDisappearanceOnlyRetiresThreads 池消失 ≠ 账号移除（§3.3b-4）：K 变 0 让池
// 从注册表消失时，只退役会话线程；账号的传输资源（Auth/usage/client 桶）不动——
// 它仍在账号全集里，资源回收只由全集差分决定。
func TestPoolDisappearanceOnlyRetiresThreads(t *testing.T) {
	spy := &retireSpy{}
	table := sdkbridge.NewClientTable()
	adapter := sdkbridge.NewCodex(nil, nil, table, sdkbridge.RotationDeps{})
	cred := &domain.AccountCredential{AccountID: 7, PATKey: "pat"}

	// 账号资源先建立（配置批次登记它：保留键只有直连）。
	table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{
		{AccountID: 7, Action: domain.ResourceRetain, Keep: []domain.RetainedEgress{{Since: 1}}},
	}})
	_, err := adapter.Prepare(cred)
	require.NoError(t, err)
	before := table.Get(7)
	require.NotNil(t, before)

	pool := newTestPoolWith(2, testPolicy(), spy.fn)
	reclaim := &poolReclaim{retire: spy.fn, apply: table.ApplyBatch}
	identitypool.CollectRetiredPools(
		&identitypool.Registry{Pools: map[int64]*identitypool.Pool{7: pool}},
		&identitypool.Registry{Pools: map[int64]*identitypool.Pool{}}, // K=0 / 类型变更 / 退出路由集合
		reclaim.retireSink(),
	)
	require.Len(t, reclaim.Threads, 2, "池消失只收集会话线程退役")
	require.Nil(t, reclaim.config, "池差分不产生账号配置批次（账号删除只由全集差分判定）")

	reclaim.run()
	require.Len(t, spy.snapshot(), 2)
	require.Same(t, before, table.Get(7),
		"账号资源仍按账号全集保留（池消失不冒充账号移除）")
}
