// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// H5 回归门：惰性 expiry 的 ctx 必须**脱离请求取消 + 有界**（P4 设计评审 D8 /
// 根 AGENTS 反模式 #5「裸 context.WithoutCancel 无界，本地 Apply 包 30s 超时」）。
//
// 惰性 expiry 跑在 accept/decline 事务**回滚之后**：写还没发生、行终态仍要落 ⇒ 不能
// 跟随请求 ctx 取消（客户端断连不该让邀请停在 pending）；但裸 WithoutCancel 会让一个
// DB 事务无界地占住连接/goroutine（慢查询、锁等待）——预算的下限口径不是「够不够
// 快」，而是「永不超过 orgInviteExpireBudget」。本用例直接观测事务收到的 ctx：
// deadline 存在且接近预算、且未被父 ctx 的取消传染。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/repository"
)

// orgExpiryBudgetStore 记录事务收到的 ctx 事实（deadline / 取消状态），并直接失败
// ⇒ expireOrgInvite 走 best-effort WARN 分支（不触真实 DB、不需要 PG）。
type orgExpiryBudgetStore struct {
	*fakeStore
	mu       sync.Mutex
	deadline time.Time
	hasDL    bool
	ctxErr   error
}

func (s *orgExpiryBudgetStore) WithTx(ctx context.Context, _ func(repository.TxStore) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadline, s.hasDL = ctx.Deadline()
	s.ctxErr = ctx.Err()
	return errors.New("injected org expiry transaction failure")
}

func TestOrgInviteExpiryContextIsBudgeted(t *testing.T) {
	bs := &orgExpiryBudgetStore{fakeStore: newFakeStore()}
	svc := &Service{store: bs, log: nil}

	// 客户端已断连（请求 ctx 被取消）：惰性 expiry 仍必须尝试落终态，且必须有上限。
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	svc.expireOrgInvite(parent, 1, 42)

	bs.mu.Lock()
	defer bs.mu.Unlock()
	require.True(t, bs.hasDL,
		"惰性 expiry 的 DB 事务必须带 deadline（AGENTS 反模式 #5：裸 context.WithoutCancel 无界）")
	require.NoError(t, bs.ctxErr,
		"事务 ctx 必须脱离请求取消（行终态不该因客户端断连停摆 = WithoutCancel 的语义）")
	remaining := time.Until(bs.deadline)
	require.Positive(t, remaining, "预算必须尚未耗尽（deadline 在未来）")
	require.LessOrEqual(t, remaining, orgInviteExpireBudget,
		"预算不得超过 orgInviteExpireBudget")
	require.Greater(t, remaining, orgInviteExpireBudget-time.Second,
		"预算应接近 orgInviteExpireBudget（不是被父 ctx/其它更短超时覆盖）")
}
