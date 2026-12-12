// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 邀请 accept 的**事务内**登录邮箱校验（spec §9.3 冻结句，复验 F3/F9）真库用例：
//
//   - 并发双 accept 同一条邀请：FOR UPDATE 行锁 + 事务内校验 ⇒ 恰一个成功，输家
//     409，成员只多一行、状态只迁移一次、审计只记一行；
//   - accept 前登录邮箱被改成他人：事务内读 users 的折叠邮箱账号集 ⇒ 404 且状态
//     不变（事务外校验/只用预读值的实现会在这里假绿）。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestPGOrgInviteAcceptConcurrentOnlyOneWins 并发双 accept：恰一个赢。
func TestPGOrgInviteAcceptConcurrentOnlyOneWins(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "accept-race")

	for round := 0; round < 5; round++ {
		email := fmt.Sprintf("race-%d@example.com", round)
		token := fmt.Sprintf("token-race-%d", round)
		invitee := createOrgUser(t, repos, email)
		inv := seedInvite(t, repos, f.org.ID, email, token, time.Now().Add(time.Hour))
		beforeAudit := orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionInviteAccept))

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = s.AcceptInvitation(ctx, invitee.ID, token)
			}()
		}
		close(start)
		wg.Wait()

		wins, conflicts := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrConflict):
				conflicts++
			default:
				t.Fatalf("第 %d 轮：并发 accept 只允许「一个成功 + 另一个 409」，得到 %v", round, err)
			}
		}
		require.Equal(t, 1, wins, "第 %d 轮：恰一个 accept 成功", round)
		require.Equal(t, 1, conflicts, "第 %d 轮：输家必须是 409（邀请已 accepted 终态）", round)

		require.Equal(t, string(domain.OrgInviteStatusAccepted), inviteStatus(t, conn, inv.ID),
			"第 %d 轮：邀请只做一次状态迁移", round)
		var memberRows int64
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT count(*) FROM org_members WHERE org_id = $1 AND user_id = $2 AND status = 'active'`,
			f.org.ID, invitee.ID).Scan(&memberRows))
		require.Equal(t, int64(1), memberRows, "第 %d 轮：org_members 只多一行", round)
		require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionInviteAccept))-beforeAudit,
			"第 %d 轮：审计只记一次 invite_accept", round)
	}
}

// TestPGOrgInviteAcceptEmailChangedInsideTx accept 前登录邮箱被改走：事务内校验必须
// 看到新值 ⇒ 404，且邀请仍 pending、没有成员行。
func TestPGOrgInviteAcceptEmailChangedInsideTx(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "accept-moved")

	user := createOrgUser(t, repos, "moved-target@example.com")
	inv := seedInvite(t, repos, f.org.ID, "moved-target@example.com", "token-moved", time.Now().Add(time.Hour))

	// 直接改库（users 没有 email 的 UpdateUser 补丁面；这是「校验前后态可变」的夹具）。
	_, err := conn.Exec(ctx, `UPDATE public.users SET email = $1 WHERE id = $2`,
		"somebody-else@example.com", user.ID)
	require.NoError(t, err)

	_, err = s.AcceptInvitation(ctx, user.ID, "token-moved")
	require.ErrorIs(t, err, ErrNotFound, "登录邮箱已不是邀请邮箱 ⇒ 404（事务内校验看到的必须是当前行）")
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, inv.ID),
		"校验失败不得改邀请状态")

	var memberRows int64
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT count(*) FROM org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, user.ID).Scan(&memberRows))
	require.Zero(t, memberRows, "校验失败不得建成员行")
}
