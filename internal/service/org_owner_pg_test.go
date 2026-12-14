// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// 组织 owner 面（P4）的真库服务层门禁：
//   - 邀请生命周期（create/resend/revoke/accept/decline + 惰性 expired）；
//   - **抢注用例**：他人邮箱 accept 必须 404（登录邮箱 == email_normalized 的事务内校验）；
//   - 转账服务面：in/out 双分录、request_key 幂等、余额不足 409、**fail-closed**
//     （资金域未装配 ⇒ 503，绝不按 0 余额/按个人静默继续）；
//   - 成员软删/额度重置/组织改名：审计行与失效面；
//   - 邀请邮件渲染（EmailTemplateInvite 占位符）。
//
// 令牌：库内只存 sha256（明文只在邮件里）⇒ 测试需要「已知 token」时用仓储原语直接
// 播种（与服务内部生成路径同为 sha256(hashCode)），不反推哈希。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// newOrgOwnerPGService 造一个 org owner 面可用的最小 Service：
//   - store = 真实仓储（PG）；
//   - orgFundReload = 计数 hook（转账 fail-closed 判据的另一面）；
//   - settings = 空快照（mail 未配置 ⇒ email_sent=false 路径）；
//   - inv = 既有测试替身。
func newOrgOwnerPGService(t *testing.T) (*Service, *repository.Repository, *pgx.Conn) {
	t.Helper()
	s, repos := newOrgPGService(t)
	s.log = nil
	s.settings = settingssnap.New(nil, nil)
	s.orgFundReload = &countingOrgFundReloader{}
	// 直连（与仓储同一个克隆库）：只用于读审计/状态等测试夹具断言（repository PG
	// 用例同款特权；不为断言新增生产读面）。
	conn, err := pgx.Connect(context.Background(), pgtest.Clone(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return s, repos, conn
}

// tokenHashOf 明文 token → 库内 sha256 hex（与 service.hashCode 逐字同源）。
func tokenHashOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// seedInvite 直接用仓储原语播种一条已知 token 的邀请（policyTx 形态）。
func seedInvite(t *testing.T, repos *repository.Repository, orgID int64, emailNormalized, token string, expiresAt time.Time) *domain.OrgInvite {
	t.Helper()
	var inv *domain.OrgInvite
	require.NoError(t, repos.WithTx(context.Background(), func(tx repository.TxStore) error {
		if err := tx.LockOrganization(context.Background(), orgID); err != nil {
			return err
		}
		var err error
		inv, err = tx.CreateOrgInvite(context.Background(), orgID, emailNormalized, tokenHashOf(token), 1, expiresAt)
		return err
	}))
	return inv
}

// createOrgUser 建一个用户（email 原样存储——注册/登录不折叠邮箱，折叠只发生在邀请面）。
func createOrgUser(t *testing.T, repos *repository.Repository, email string) *domain.User {
	t.Helper()
	u, err := repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	return u
}

// ownerFixture 建 owner + 另一个用户 + 组织（owner 是 active owner 成员）。
type ownerFixture struct {
	owner *domain.User
	other *domain.User
	org   *domain.Organization
}

func newOwnerFixture(t *testing.T, s *Service, repos *repository.Repository, suffix string) ownerFixture {
	t.Helper()
	f := ownerFixture{
		owner: createOrgUser(t, repos, "owner-"+suffix+"@example.com"),
		other: createOrgUser(t, repos, "other-"+suffix+"@example.com"),
	}
	org, err := s.CreateOrganization(context.Background(), "org-"+suffix, f.owner.ID)
	require.NoError(t, err)
	f.org = org
	_, err = s.ReplaceOrgMembers(context.Background(), org.ID, f.owner.ID, []int64{f.owner.ID})
	require.NoError(t, err)
	return f
}

// inviteStatus 直读邀请状态（测试夹具断言终态）。
func inviteStatus(t *testing.T, conn *pgx.Conn, inviteID int64) string {
	t.Helper()
	var status string
	require.NoError(t, conn.QueryRow(context.Background(),
		`SELECT status FROM org_invites WHERE id = $1`, inviteID).Scan(&status))
	return status
}

// orgAuditCount 审计行数（action="" = 全部）。
func orgAuditCount(t *testing.T, conn *pgx.Conn, orgID int64, action string) int64 {
	t.Helper()
	var n int64
	if action == "" {
		require.NoError(t, conn.QueryRow(context.Background(),
			`SELECT count(*) FROM org_audit_log WHERE org_id = $1`, orgID).Scan(&n))
		return n
	}
	require.NoError(t, conn.QueryRow(context.Background(),
		`SELECT count(*) FROM org_audit_log WHERE org_id = $1 AND action = $2`, orgID, action).Scan(&n))
	return n
}

// TestPGOrgInviteLifecycle 邀请状态机：pending → accepted / declined / revoked /
// expired；resend 复用同一 pending 行；重复邀请 409；**他人邮箱 accept 404**。
func TestPGOrgInviteLifecycle(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "invites")

	// —— 创建（service 路径）+ 重复 409 + email_sent=false（mail 未配置）——
	inv, sent, err := s.CreateOrgInvite(ctx, f.org.ID, f.owner.ID, "  Invitee@Example.com  ")
	require.NoError(t, err)
	require.False(t, sent, "mail 未配置 ⇒ email_sent=false（邀请仍有效）")
	require.Equal(t, "invitee@example.com", inv.EmailNormalized, "email_normalized = lower(trim)")
	require.Equal(t, domain.OrgInviteStatusPending, inv.Status)
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionInviteCreate)))

	_, _, err = s.CreateOrgInvite(ctx, f.org.ID, f.owner.ID, "invitee@example.com")
	require.ErrorIs(t, err, ErrConflict, "同组织同邮箱重复 pending ⇒ 409")

	// 已在组织内的邮箱 ⇒ 409（邀请成员没有意义）。
	_, _, err = s.CreateOrgInvite(ctx, f.org.ID, f.owner.ID, f.owner.Email)
	require.ErrorIs(t, err, ErrConflict)

	// —— 抢注用例：他人邮箱 accept ⇒ 404（登录邮箱必须等于 email_normalized）——
	invitee := createOrgUser(t, repos, "invitee2@example.com")
	wrong := createOrgUser(t, repos, "wrong@example.com")
	seed := seedInvite(t, repos, f.org.ID, "invitee2@example.com", "token-accept-1", time.Now().Add(time.Hour))
	_, err = s.AcceptInvitation(ctx, wrong.ID, 0, "token-accept-1")
	require.ErrorIs(t, err, ErrNotFound, "他人邮箱 accept 必须 404（不暴露邀请存在性）")
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, seed.ID), "抢注尝试不得改状态")

	// —— 正常 accept：成员落库（role=member）+ 邀请 accepted + 审计 ——
	accepted, err := s.AcceptInvitation(ctx, invitee.ID, 0, "token-accept-1")
	require.NoError(t, err)
	require.Equal(t, f.org.Name, accepted.OrgName)
	require.Equal(t, domain.OrgRoleMember, accepted.Role)
	me, err := s.GetMyOrgMembership(ctx, invitee.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrgRoleMember, me.Role, "邀请恒为 member")
	require.Equal(t, string(domain.OrgInviteStatusAccepted), inviteStatus(t, conn, seed.ID))
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionInviteAccept)))

	// —— 重复 accept：邀请已 accepted ⇒ 409（终态不再迁移）——
	_, err = s.AcceptInvitation(ctx, invitee.ID, 0, "token-accept-1")
	require.ErrorIs(t, err, ErrConflict)

	// —— 过期 accept：4xx + 惰性落 expired 终态（独立短事务，提交可见）——
	lateUser := createOrgUser(t, repos, "late@example.com")
	expiredInv := seedInvite(t, repos, f.org.ID, "late@example.com", "token-expired", time.Now().Add(-time.Minute))
	_, err = s.AcceptInvitation(ctx, lateUser.ID, 0, "token-expired")
	require.ErrorIs(t, err, ErrInvalidInput, "过期 accept 必须 4xx")
	require.Equal(t, string(domain.OrgInviteStatusExpired), inviteStatus(t, conn, expiredInv.ID),
		"过期行必须落 expired 终态（惰性 expiry）")

	// —— resend：复用同一 pending 行，token_hash 变化、expires 后移 ——
	resend := seedInvite(t, repos, f.org.ID, "resend@example.com", "token-old", time.Now().Add(time.Hour))
	refreshed, sent, err := s.ResendOrgInvite(ctx, f.org.ID, f.owner.ID, resend.ID)
	require.NoError(t, err)
	require.False(t, sent)
	require.Equal(t, resend.ID, refreshed.ID, "resend 复用同一行（部分唯一索引）")
	require.NotEqual(t, tokenHashOf("token-old"), refreshed.TokenHash)
	require.True(t, refreshed.ExpiresAt.After(resend.ExpiresAt))

	// —— revoke：pending → revoked 终态；再 accept 409 ——
	revoke := seedInvite(t, repos, f.org.ID, "revoke@example.com", "token-revoke", time.Now().Add(time.Hour))
	revoked, err := s.RevokeOrgInvite(ctx, f.org.ID, f.owner.ID, revoke.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrgInviteStatusRevoked, revoked.Status)
	require.Equal(t, string(domain.OrgInviteStatusRevoked), inviteStatus(t, conn, revoke.ID))
	revokeUser := createOrgUser(t, repos, "revoke@example.com")
	_, err = s.AcceptInvitation(ctx, revokeUser.ID, 0, "token-revoke")
	require.ErrorIs(t, err, ErrConflict, "revoked 邀请不能再 accept（4xx）")

	// —— decline：pending → declined 终态 ——
	declineUser := createOrgUser(t, repos, "decline@example.com")
	declineInv := seedInvite(t, repos, f.org.ID, "decline@example.com", "token-decline", time.Now().Add(time.Hour))
	orgName, err := s.DeclineInvitation(ctx, declineUser.ID, 0, "token-decline")
	require.NoError(t, err)
	require.Equal(t, f.org.Name, orgName)
	require.Equal(t, string(domain.OrgInviteStatusDeclined), inviteStatus(t, conn, declineInv.ID))
	_, err = s.DeclineInvitation(ctx, declineUser.ID, 0, "token-decline")
	require.ErrorIs(t, err, ErrConflict, "declined 是终态")

	// —— 本人面：只回自己的 pending 邀请 ——
	listUser := createOrgUser(t, repos, "listme@example.com")
	seedInvite(t, repos, f.org.ID, "listme@example.com", "token-list", time.Now().Add(time.Hour))
	my, err := s.ListMyInvitations(ctx, listUser.ID)
	require.NoError(t, err)
	require.Len(t, my, 1)
	require.Equal(t, f.org.Name, my[0].OrgName)
	require.Equal(t, domain.OrgInviteStatusPending, my[0].Status)
}

// TestPGOrgOwnerCommands 成员软删 / 额度重置 / 组织改名 / 成员资金面：审计与失效面。
func TestPGOrgOwnerCommands(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "owner")

	// 补一个成员（替换式写面）。
	member := createOrgUser(t, repos, "member-owner@example.com")
	_, err := s.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	// —— roster（service 面：O(成员) 分页读面，只回额度计数器；P5 S1/S2）——
	roster, total, err := s.ListOrgRoster(ctx, f.org.ID, "", 0, 0)
	require.NoError(t, err)
	require.Len(t, roster, 2)
	require.Equal(t, int64(2), total, "total = active 成员总数（与分页无关）")
	require.Equal(t, domain.OrgRoleOwner, roster[0].Role, "owner 排前")

	// 分页：limit 钳制到 200、offset 生效；页大小与 total 解耦。
	page, total, err := s.ListOrgRoster(ctx, f.org.ID, "", 1, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, int64(2), total)
	require.Equal(t, f.owner.ID, page[0].UserID)
	page2, total, err := s.ListOrgRoster(ctx, f.org.ID, "", 1, 1)
	require.NoError(t, err)
	require.Len(t, page2, 1)
	require.Equal(t, int64(2), total)
	require.NotEqual(t, page[0].UserID, page2[0].UserID, "offset 翻页不得重复同一行")
	oversized, total, err := s.ListOrgRoster(ctx, f.org.ID, "", 999, 0)
	require.NoError(t, err)
	require.Len(t, oversized, 2, "limit 超上限按 200 钳制（service 权威）")
	require.Equal(t, int64(2), total)

	// —— roster 的 q（org-admin-completeness S3 / A7）：email 子串 + 过滤后 total ——
	filtered, total, err := s.ListOrgRoster(ctx, f.org.ID, "  MEMBER  ", 0, 0)
	require.NoError(t, err, "q 前后空白由 service trim（空 = 不过滤）")
	require.Len(t, filtered, 1)
	require.Equal(t, member.ID, filtered[0].UserID)
	require.Equal(t, int64(1), total, "total 是过滤后计数")
	// 超长 q ⇒ 400（不静默忽略：忽略会让「搜不到」变成看不出原因的静默行为）。
	_, _, err = s.ListOrgRoster(ctx, f.org.ID, strings.Repeat("x", 129), 0, 0)
	require.ErrorIs(t, err, ErrInvalidInput, "q 长度上限 128（与组织搜索同源）")

	// —— 成员资金面：limit 写 0 同时清 used（K8）——
	limit := int64(250)
	_, err = s.UpdateOrgMemberFundsByOwner(ctx, f.org.ID, f.owner.ID, member.ID, domain.OrgMemberFundPatch{
		UseOrgBalance: boolPtr(true), SpendLimitMillis: &limit,
	})
	require.NoError(t, err)
	// 直连造「已用 77」（结算车道的累加由 P3 额度门覆盖；这里只验 K8 清零写点）。
	_, err = conn.Exec(ctx, `UPDATE org_members SET spend_used_millis = 77 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID)
	require.NoError(t, err)
	zero := int64(0)
	got, err := s.UpdateOrgMemberFundsByOwner(ctx, f.org.ID, f.owner.ID, member.ID, domain.OrgMemberFundPatch{
		SpendLimitMillis: &zero,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), got.SpendUsedMillis, "limit=0（不限）必须同时清 used")
	require.Equal(t, int64(2), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionMemberFunds)), "两次 PATCH 各写一行审计")

	// —— 额度重置：清零 + 审计 prev_amount ——
	_, err = conn.Exec(ctx, `UPDATE org_members SET spend_used_millis = 99 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID)
	require.NoError(t, err)
	prev, err := s.ResetOrgMemberBudgetByOwner(ctx, f.org.ID, f.owner.ID, member.ID)
	require.NoError(t, err)
	require.Equal(t, int64(99), prev, "重置返回清零前的已用额")
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionBudgetReset)))
	var prevAmount int64
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT prev_amount FROM org_audit_log WHERE org_id = $1 AND action = 'budget_reset'`,
		f.org.ID).Scan(&prevAmount))
	require.Equal(t, int64(99), prevAmount, "审计行必须记 prev_amount")

	// —— 组织改名：审计 org_patch + 名称生效 ——
	patched, err := s.PatchOwnerOrganization(ctx, f.org.ID, f.owner.ID, "renamed-org")
	require.NoError(t, err)
	require.Equal(t, "renamed-org", patched.Name)
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionOrgPatch)))

	// —— 主人摘要：组织 + 钱包 + 成员数 + pending 邀请数 ——
	summary, err := s.GetOrgOwnerSummary(ctx, f.org.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), summary.MemberCount)
	require.Equal(t, f.org.ID, summary.Wallet.OrgID)

	// —— 成员软删：/me 404 + 授权快照剔除 + 审计 ——
	removal, err := s.RemoveOrgMemberByOwner(ctx, f.org.ID, f.owner.ID, member.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrgMembershipStatusRemoved, removal.Status)
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionMemberRemove)))
	_, err = s.GetMyOrgMembership(ctx, member.ID)
	require.ErrorIs(t, err, ErrNotFound, "removed 成员的本人面 404")
	facts, err := repos.LoadOrgMemberships(ctx)
	require.NoError(t, err)
	require.Len(t, facts, 1, "授权快照只含 active 成员")

	// —— 非 owner 的写命令一律 404（事务内二次校验，K9）——
	_, err = s.PatchOwnerOrganization(ctx, f.org.ID, member.ID, "hijack")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.RemoveOrgMemberByOwner(ctx, f.org.ID, member.ID, f.owner.ID)
	require.ErrorIs(t, err, ErrNotFound)

	// —— 审计读面（org-admin-completeness S3 / A8）：本组织、id 降序、分页 ——
	// 上面已经写了 5 行审计（member_funds ×2 / budget_reset / org_patch / member_remove），
	// 最新的在最前 ⇒ 首行是 member_remove。
	audit, err := s.ListOrgAudit(ctx, f.org.ID, 0, 0)
	require.NoError(t, err)
	require.Len(t, audit, 5, "本组织的全部审计行（缺省 limit 50 覆盖）")
	require.Equal(t, domain.OrgAuditActionMemberRemove, audit[0].Action, "id 降序（最新在最前）")
	for _, e := range audit {
		require.Equal(t, f.org.ID, e.OrgID, "只回本组织的行")
	}
	auditPage, err := s.ListOrgAudit(ctx, f.org.ID, 1, 1)
	require.NoError(t, err)
	require.Len(t, auditPage, 1, "limit=1/offset=1 ⇒ 第二新的一行（service 只钳制不重排）")
	require.Equal(t, domain.OrgAuditActionOrgPatch, auditPage[0].Action)
	// 负数 offset 归零（与 roster 同口径），不是错误。
	require.Len(t, mustAudit(t, s, f.org.ID, 1, -5), 1)
}

// mustAudit 直接调审计读面并要求无错（负 offset/超大 limit 的钳制断言用）。
func mustAudit(t *testing.T, s *Service, orgID int64, limit, offset int) []*domain.OrgAuditEntry {
	t.Helper()
	rows, err := s.ListOrgAudit(context.Background(), orgID, limit, offset)
	require.NoError(t, err)
	return rows
}

// TestPGOrgTransferService 转账服务面：双分录 + 幂等 + 余额不足 409 + **fail-closed**。
func TestPGOrgTransferService(t *testing.T) {
	ctx := context.Background()
	s, repos, _ := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "transfer")
	hook := s.orgFundReload.(*countingOrgFundReloader)
	require.NoError(t, repos.UpdateUserBalance(ctx, f.owner.ID, 1000))

	// in：个人余额 → 组织；成功后恰 kick 一次资金域重载。
	res, err := s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 200, RequestKey: "svc-in",
	})
	require.NoError(t, err)
	require.False(t, res.Duplicated)
	require.Equal(t, int64(200), res.Wallet.Balance)
	require.Equal(t, int32(1), hook.n.Load(), "转账成功后必须 kick 资金域重载（AX5）")

	// 幂等重放：不重复动账、不再 kick。
	res, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 200, RequestKey: "svc-in",
	})
	require.NoError(t, err)
	require.True(t, res.Duplicated)
	require.Equal(t, int32(1), hook.n.Load(), "幂等重放不得 kick")

	// out：缺省 target = 调用者自己（spec §19 允许 1:1 转给自己）。
	res, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionOut, AmountMillis: 50, RequestKey: "svc-out-self",
	})
	require.NoError(t, err)
	require.Equal(t, f.owner.ID, res.TargetUserID)
	require.Equal(t, int64(150), res.Wallet.Balance)

	// 非本组织成员不得收款（404）。
	_, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionOut, AmountMillis: 10, RequestKey: "svc-out-other",
		TargetUserID: f.other.ID,
	})
	require.ErrorIs(t, err, ErrNotFound)

	// request_key 必填（400）。
	_, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 1,
	})
	require.ErrorIs(t, err, ErrInvalidInput, "request_key 必填幂等")

	// in 余额不足 ⇒ 409（ErrConflict）。
	_, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 1_000_000, RequestKey: "svc-in-big",
	})
	require.ErrorIs(t, err, ErrConflict)

	// out 余额不足 ⇒ 409。
	_, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionOut, AmountMillis: 1_000_000, RequestKey: "svc-out-big",
	})
	require.ErrorIs(t, err, ErrConflict)

	// **fail-closed**：资金域未装配（billing 关闭）⇒ 503，绝不按 0 余额/按个人继续。
	s.orgFundReload = nil
	_, err = s.TransferOrgFunds(ctx, f.org.ID, f.owner.ID, domain.OrgTransferRequest{
		Direction: domain.OrgTransferDirectionIn, AmountMillis: 1, RequestKey: "svc-failclosed",
	})
	require.ErrorIs(t, err, ErrUnavailable)
}

// TestRenderMailTemplateInvite 邀请邮件渲染：{{token}}/{{org_name}}/{{expires_days}}/
// {{app_name}} 全部替换；其它 purpose 的占位符集不受影响（与 balance_warning 同款
// 「按 purpose 选占位符集」纪律）。
func TestRenderMailTemplateInvite(t *testing.T) {
	vars := map[string]string{
		"app_name": "c3api", "token": "tok-123", "org_name": "Acme", "expires_days": "7",
		"code": "123456", "ttl_minutes": "10",
	}
	subj, body := RenderMailTemplate(nil, domain.EmailTemplateInvite, vars)
	require.Contains(t, subj, "c3api")
	require.Contains(t, body, "Acme")
	require.Contains(t, body, "tok-123")
	require.Contains(t, body, "7 days")
	require.NotContains(t, body, "{{")

	// reset_code 的占位符集不含 token/org_name/expires_days ⇒ 它们的字面量不被替换
	// （默认模板里没有这些占位符，渲染结果必须与「只给 code/ttl/app_name」完全一致）。
	narrow := map[string]string{"app_name": "c3api", "code": "123456", "ttl_minutes": "10"}
	s1, b1 := RenderMailTemplate(nil, domain.EmailTemplateResetCode, vars)
	s2, b2 := RenderMailTemplate(nil, domain.EmailTemplateResetCode, narrow)
	require.Equal(t, s2, s1)
	require.Equal(t, b2, b1, "非 invite purpose 不得因新 purpose 改变替换集")
}

// TestPGOrgInviteLazyExpiryKeepsResentInvite 惰性 expired 迁移的**时间谓词**（D3 竞态）：
//
// 真实交错（accept 事务因「已过期」回滚 → 并发 resend 先把同一行续期到未来 →
// accept 的失败侧再用独立短事务落 expired）无法在单进程里确定性复现，但它的**判定点**
// 只有一个：expireOrgInvite 的迁移语句。本用例把那一刻的状态造出来（行已续期到未来），
// 再跑同一实现：
//   - 续期到未来的 pending 行**不得**被迁成 expired（本修复前：会被误杀 ⇒ 用户拿新
//     token accept 得 409）；
//   - 对照：真正过期的 pending 行仍必须落 expired（时间谓词不得把惰性 expiry 关掉）。
func TestPGOrgInviteLazyExpiryKeepsResentInvite(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "invite-expiry-race")

	// ① 播种一条**已过期但仍是 pending** 的邀请（惰性 expiry 还没落终态）。
	inv := seedInvite(t, repos, f.org.ID, "race@example.com", "token-race", time.Now().Add(-time.Minute))

	// ② 并发 resend 先赢：同一行续期到 +7 天（旧 token 失效、新 token 未来才过期）。
	refreshed, _, err := s.ResendOrgInvite(ctx, f.org.ID, f.owner.ID, inv.ID)
	require.NoError(t, err)
	require.Equal(t, inv.ID, refreshed.ID)
	require.True(t, refreshed.ExpiresAt.After(time.Now().Add(6*24*time.Hour)), "resend 必须把 expires_at 刷到未来")

	// ③ accept 的失败侧：按 errOrgInviteExpired 走独立短事务落终态（就是生产那条路径）。
	s.expireOrgInvite(ctx, f.org.ID, inv.ID)

	// ④ 行必须仍是 pending，且 expires_at 不被改写（新 token 仍然有效）。
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, inv.ID),
		"刚 resend 到未来的邀请不得被惰性 expiry 误杀（D3 竞态）")
	var expiresAt time.Time
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT expires_at FROM org_invites WHERE id = $1`, inv.ID).Scan(&expiresAt))
	require.True(t, expiresAt.After(time.Now()), "误迁移不得改动 expires_at")

	// ⑤ 对照：真过期的 pending 行仍会被迁成 expired（时间谓词只挡「未过期」）。
	stillExpired := seedInvite(t, repos, f.org.ID, "still-expired@example.com", "token-still", time.Now().Add(-time.Minute))
	s.expireOrgInvite(ctx, f.org.ID, stillExpired.ID)
	require.Equal(t, string(domain.OrgInviteStatusExpired), inviteStatus(t, conn, stillExpired.ID),
		"真过期行必须照旧落 expired 终态（惰性 expiry 语义不变）")
}

// ---------------------------------------------------------------------------
// S1（org-member-selfservice）：邀请的 `{id}` 会话面定位
//   A1 列表含 id（且仅 pending）；`{id}` accept 成功建 membership；`{token}` 行为不变
//   A2 `{id,token}` 同给 ⇒ 400；什么都不给 ⇒ 400；他人 id ⇒ 404（由闭包判据产生）；
//      非 pending ⇒ 409（与 `{token}` 同一闭包、同码）；不存在的 id ⇒ 404
// ---------------------------------------------------------------------------

// TestPGOrgInviteByID A1+A2 的 `{id}` 分支（与 token 路径**同一个事务闭包**）。
//
// 本用例钉的是「id 只定位、不授权」这条边界：他人 id 必须 404 且状态不变（授权判据在
// 闭包内的 orgInviteRecipient）；非 pending 必须 409（与 token 路径同一条判定分支）；
// 两种定位都给 ⇒ 400（不猜用户意图）。
func TestPGOrgInviteByID(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "invite-by-id")

	invitee := createOrgUser(t, repos, "by-id@example.com")
	inv := seedInvite(t, repos, f.org.ID, "by-id@example.com", "token-by-id", time.Now().Add(time.Hour))

	// —— A1：本人面列表必须回 id（会话面定位键），且只回 pending ——
	my, err := s.ListMyInvitations(ctx, invitee.ID)
	require.NoError(t, err)
	require.Len(t, my, 1)
	require.Equal(t, inv.ID, my[0].ID, "列表必须回邀请 id（否则提示条无法按 id 操作）")
	require.Equal(t, f.org.ID, my[0].OrgID, "org_id 只用于服务层内部定位")
	require.Equal(t, domain.OrgInviteStatusPending, my[0].Status)

	// —— A2：`{id,token}` 同给 ⇒ 400（恰一）；都缺 ⇒ 400 ——
	_, err = s.AcceptInvitation(ctx, invitee.ID, inv.ID, "token-by-id")
	require.ErrorIs(t, err, ErrInvalidInput, "id 与 token 同给必须是 400（不猜用户意图）")
	_, err = s.AcceptInvitation(ctx, invitee.ID, 0, "")
	require.ErrorIs(t, err, ErrInvalidInput, "id 与 token 都缺必须是 400")
	_, err = s.DeclineInvitation(ctx, invitee.ID, inv.ID, "token-by-id")
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = s.DeclineInvitation(ctx, invitee.ID, 0, "")
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, inv.ID),
		"400 的判定在事务之前，邀请状态不得变化")

	// —— A2：他人 id ⇒ 404（由闭包内的收件人判据产生，不在 id 分支做邮箱比较）——
	wrong := createOrgUser(t, repos, "by-id-wrong@example.com")
	_, err = s.AcceptInvitation(ctx, wrong.ID, inv.ID, "")
	require.ErrorIs(t, err, ErrNotFound, "他人 id accept 必须 404（不暴露邀请存在性）")
	require.Equal(t, string(domain.OrgInviteStatusPending), inviteStatus(t, conn, inv.ID),
		"越域 accept 不得改状态")
	var memberRows int64
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT count(*) FROM org_members WHERE org_id = $1 AND user_id = $2`, f.org.ID, wrong.ID).Scan(&memberRows))
	require.Zero(t, memberRows, "越域 accept 不得建成员行")

	// —— A1：`{id}` accept 成功 ⇒ 成员落库 + 状态迁移 + 审计 ——
	accepted, err := s.AcceptInvitation(ctx, invitee.ID, inv.ID, "")
	require.NoError(t, err)
	require.Equal(t, f.org.Name, accepted.OrgName)
	require.Equal(t, domain.OrgRoleMember, accepted.Role, "邀请恒为 member")
	me, err := s.GetMyOrgMembership(ctx, invitee.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrgRoleMember, me.Role)
	require.Equal(t, string(domain.OrgInviteStatusAccepted), inviteStatus(t, conn, inv.ID))
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionInviteAccept)),
		"按 id accept 与按 token 同一闭包 ⇒ 审计动作相同（invite_accept）")

	// —— A2：非 pending ⇒ 409（复用闭包与 `{token}` 同码）——
	_, err = s.AcceptInvitation(ctx, invitee.ID, inv.ID, "")
	require.ErrorIs(t, err, ErrConflict, "已 accepted 的邀请再按 id accept ⇒ 409")
	_, err = s.DeclineInvitation(ctx, invitee.ID, inv.ID, "")
	require.ErrorIs(t, err, ErrConflict, "已 accepted 的邀请按 id decline ⇒ 409")

	// —— A2：不存在的 id ⇒ 404（定位读缺失，与 token 的「不存在」同码）——
	_, err = s.AcceptInvitation(ctx, invitee.ID, inv.ID+100000, "")
	require.ErrorIs(t, err, ErrNotFound)

	// —— A1 对照：`{token}` 路径行为不变（decline 走 token）——
	declineUser := createOrgUser(t, repos, "by-id-decline@example.com")
	declineInv := seedInvite(t, repos, f.org.ID, "by-id-decline@example.com", "token-by-id-decline", time.Now().Add(time.Hour))
	orgName, err := s.DeclineInvitation(ctx, declineUser.ID, 0, "token-by-id-decline")
	require.NoError(t, err)
	require.Equal(t, f.org.Name, orgName)
	require.Equal(t, string(domain.OrgInviteStatusDeclined), inviteStatus(t, conn, declineInv.ID))

	// —— `{id}` decline 成功（另一条 pending 邀请）——
	declineByID := createOrgUser(t, repos, "by-id-decline2@example.com")
	declineByIDInv := seedInvite(t, repos, f.org.ID, "by-id-decline2@example.com", "token-by-id-decline2", time.Now().Add(time.Hour))
	orgName, err = s.DeclineInvitation(ctx, declineByID.ID, declineByIDInv.ID, "")
	require.NoError(t, err)
	require.Equal(t, f.org.Name, orgName)
	require.Equal(t, string(domain.OrgInviteStatusDeclined), inviteStatus(t, conn, declineByIDInv.ID))
	require.Zero(t, orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionInviteAccept))-1,
		"decline 不写 invite_accept 审计（与 token 路径同构）")
}

// ---------------------------------------------------------------------------
// S2（org-member-selfservice）：成员**自退**
//   A3 成功（软删 + member_leave 审计 + 授权快照失效）；owner ⇒ 409；
//      非成员 ⇒ 404；重复 ⇒ 404；行保留可再激活；在途额度/流水不动
// ---------------------------------------------------------------------------

// TestPGOrgMemberLeave 成员自退（POST /api/user/me/org/leave）。
//
// 本用例钉住 spec §6 S2 的四条结论 + 两条「不做的事」：
//   - 成功：`org_members.status='removed'`（**不硬删**）+ 审计 `member_leave`
//     （actor = target = 本人）+ `invalidateOrgMembership`（Users 必须发：只发
//     Multipliers 不会重载 membership 快照）；
//   - owner ⇒ 409（**不**降级成 404：他是成员，只是这个动作不允许）；
//   - 非成员 / 重复 ⇒ 404；
//   - `spend_used_millis` 保留、行可被重新邀请再激活（软删是「退出」不是「注销」）。
func TestPGOrgMemberLeave(t *testing.T) {
	ctx := context.Background()
	s, repos, conn := newOrgOwnerPGService(t)
	f := newOwnerFixture(t, s, repos, "member-leave")

	member := createOrgUser(t, repos, "leaver@example.com")
	_, err := s.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	// 给成员一个「已用额度」与非零流水，用来证明自退**不清**它们。
	_, err = conn.Exec(ctx, `UPDATE public.org_members SET spend_used_millis = 4242 WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID)
	require.NoError(t, err)

	// 失效面：成员集合变化必须发 Users（授权快照）+ Multipliers（政策/资金域）。
	rec := &invRecorder{}
	s.inv = rec

	out, err := s.LeaveMyOrganization(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, member.ID, out.UserID)
	require.Equal(t, domain.OrgMembershipStatusRemoved, out.Status, "自退 = 软删（status=removed）")

	// ① 行保留（不硬删）+ spend_used_millis 保留。
	var (
		status string
		used   int64
		rows   int64
	)
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT status, spend_used_millis FROM public.org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID).Scan(&status, &used))
	require.Equal(t, "removed", status)
	require.Equal(t, int64(4242), used, "已用额度保留（自退不是额度重置）")
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT count(*) FROM public.org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID).Scan(&rows))
	require.Equal(t, int64(1), rows, "行必须保留（历史与在途 org 结算行的归属锚）")

	// ② 审计：member_leave，actor = target = 本人。
	require.Equal(t, int64(1), orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionMemberLeave)))
	var (
		actor, target int64
	)
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT actor_id, target_user_id FROM public.org_audit_log
		  WHERE org_id = $1 AND action = $2`, f.org.ID, string(domain.OrgAuditActionMemberLeave)).
		Scan(&actor, &target))
	require.Equal(t, member.ID, actor, "自退的 actor 是本人")
	require.Equal(t, member.ID, target, "自退的 target 也是本人（与 member_remove 的 owner→别人 不同）")
	require.Zero(t, orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionMemberRemove)),
		"不得复用 member_remove（否则审计分不清「被移除」与「自己走的」）")

	// ③ 失效面：Users + Multipliers。
	require.Equal(t, 1, rec.countKind("users"),
		"自退必须发 inv.Users()（membership 快照随 Auth.Reload 刷新，否则退出的成员仍能过 OrgScope 到 auth-sync 周期）")
	require.GreaterOrEqual(t, rec.countKind("multipliers"), 1)

	// ④ 本人面立刻 404（无 active 资格）。
	_, err = s.GetMyOrgMembership(ctx, member.ID)
	require.ErrorIs(t, err, ErrNotFound)

	// ⑤ 重复自退 ⇒ 404（幂等由「没有 active 行」表达，不是静默成功）。
	_, err = s.LeaveMyOrganization(ctx, member.ID)
	require.ErrorIs(t, err, ErrNotFound, "重复自退必须 404（无 active 资格）")

	// ⑥ owner 自退 ⇒ 409（U1），且 owner 行仍是 active owner。
	_, err = s.LeaveMyOrganization(ctx, f.owner.ID)
	require.ErrorIs(t, err, ErrConflict, "owner 不能退出组织（所有权转让另立单）")
	require.Contains(t, err.Error(), "owner cannot leave")
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT status FROM public.org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, f.owner.ID).Scan(&status))
	require.Equal(t, "active", status, "409 不得改 owner 行")
	require.Zero(t, orgAuditCount(t, conn, f.org.ID, string(domain.OrgAuditActionMemberLeave))-1,
		"owner 的 409 不得写 member_leave 审计")

	// ⑦ 非成员 ⇒ 404（从未入组的人）。
	outsider := createOrgUser(t, repos, "never-member@example.com")
	_, err = s.LeaveMyOrganization(ctx, outsider.ID)
	require.ErrorIs(t, err, ErrNotFound)

	// ⑧ 软删可原地再激活：同一行重新 accept 邀请（role=member、active），created_at 不变。
	var createdAt time.Time
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT created_at FROM public.org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID).Scan(&createdAt))
	seedInvite(t, repos, f.org.ID, "leaver@example.com", "token-rejoin", time.Now().Add(time.Hour))
	accepted, err := s.AcceptInvitation(ctx, member.ID, 0, "token-rejoin")
	require.NoError(t, err)
	require.Equal(t, domain.OrgRoleMember, accepted.Role)
	me, err := s.GetMyOrgMembership(ctx, member.ID)
	require.NoError(t, err)
	require.Equal(t, domain.OrgRoleMember, me.Role)
	require.Equal(t, int64(4242), me.SpendUsedMillis, "再激活不改已用额度（软删不是清零）")
	var createdAtAfter time.Time
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT created_at FROM public.org_members WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID).Scan(&createdAtAfter))
	require.True(t, createdAt.Equal(createdAtAfter), "原地再激活保留 created_at（同一行）")
}
