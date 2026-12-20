// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// P4 owner 面在 fake 事务面上的占位实现：让 *fakeTx / *fakeStore 继续满足
// repository.TxStore / service.Store（既有用例零改动）。
//
// P4 的行为验收全部在**真库**（`org_owner_pg_test.go` / `org_invites_pg_test.go` /
// `org_transfer_pg_test.go`）：转账双分录、幂等、锁序并发、邀请状态机都依赖真实
// PG 约束/行锁，fake 的暂存视图表达不了（也不该表达——那会造出第二套锁语义）。
// 这些 stub 只在**未使用**时被接口满足性检查调用（`var _ ...`）。

import (
	"context"
	"errors"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// errOrgOwnerFakeUnimplemented P4 owner 面 fake 未实现（只在误调用时出现）。
var errOrgOwnerFakeUnimplemented = errors.New("org owner fake: not implemented")

// --- fakeStore（service.Store 读面） ---

func (f *fakeStore) GetOrgOwnerSummary(ctx context.Context, orgID int64) (*domain.OrgOwnerSummary, error) {
	return nil, repository.ErrNotFound
}

// ListOrgRoster roster 替身：分页读面（只回额度计数器；P5 S1/S2）。fake 不模拟
// usage_logs 聚合——那正是被删除的缺陷；总量按传入 limit/offset 截断以保留分页语义。
func (f *fakeStore) ListOrgRoster(ctx context.Context, orgID int64, q string, limit, offset int) ([]*domain.OrgRosterMember, int64, error) {
	return nil, 0, nil
}

// ListOrgAudit 组织审计替身（org-admin-completeness S3）：行为验收在真库
// （repository/org_owner_pg_test.go 的排序与分页用例）。
func (f *fakeStore) ListOrgAudit(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgAuditEntry, error) {
	return nil, nil
}

func (f *fakeStore) ListOrgTransferLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	return nil, nil
}

func (f *fakeStore) GetMyOrgMembership(ctx context.Context, userID int64) (*domain.MyOrgMembership, error) {
	return nil, repository.ErrNotFound
}

// ActiveOrgMembership 成员自退的前置读（S2）：fake 一律「无成员资格」——自退的行为
// 验收在真库（service/org_owner_pg_test.go 的 Leave 用例），fake 不模拟事务/锁语义。
func (f *fakeStore) ActiveOrgMembership(ctx context.Context, userID int64) (int64, domain.OrgRole, bool, error) {
	return 0, "", false, nil
}

func (f *fakeStore) LoadOrgMemberships(ctx context.Context) ([]domain.OrgMembershipFact, error) {
	return nil, nil
}

func (f *fakeStore) ListOrgInvites(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgInvite, int64, error) {
	return nil, 0, nil
}

func (f *fakeStore) ListMyInvitations(ctx context.Context, emailNormalized string) ([]*domain.MyInvitation, error) {
	return nil, nil
}

func (f *fakeStore) GetOrgInviteByToken(ctx context.Context, tokenHash string) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

// GetOrgInviteRef 邀请定位投影（S1 的 `{id}` 分支）：fake 未实现——id 分支的行为
// 验收在真库（service/org_owner_pg_test.go 的 Invite 用例），fake 不复制判据。
func (f *fakeStore) GetOrgInviteRef(ctx context.Context, inviteID int64) (*domain.OrgInviteRef, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) GetOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

// --- fakeTx（repository.TxStore 写面） ---

func (t *fakeTx) LockOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) LockOrganizationKeyShare(ctx context.Context, orgID int64) error {
	return errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) LockOrgOwner(ctx context.Context, orgID, userID int64) error {
	return errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) LockOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) TransferOrgFunds(ctx context.Context, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) RemoveOrgMember(ctx context.Context, orgID, targetUserID, actorID int64) (*domain.OrgMember, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

// LeaveOrgMember 成员自退（S2）：fake 未实现——锁序/owner 二次校验的验收在真库。
func (t *fakeTx) LeaveOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) InsertOrgAudit(ctx context.Context, e *domain.OrgAuditEntry) error {
	return errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) PatchOrganizationAudited(ctx context.Context, orgID int64, name string, actorID int64, action domain.OrgAuditAction) (*domain.Organization, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) CreateOrgInvite(ctx context.Context, orgID int64, emailNormalized, tokenHash string, invitedBy int64, expiresAt time.Time) (*domain.OrgInvite, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) ResendOrgInvite(ctx context.Context, orgID, inviteID int64, tokenHash string, expiresAt time.Time) (*domain.OrgInvite, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) RevokeOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) LockOrgInviteByToken(ctx context.Context, orgID int64, tokenHash string) (*domain.OrgInvite, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) MarkOrgInviteStatus(ctx context.Context, orgID, inviteID int64, status domain.OrgInviteStatus) (*domain.OrgInvite, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) AcceptOrgInviteMembership(ctx context.Context, orgID, inviteID, userID int64) (*domain.OrgMember, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

// 邀请创建的事务内同连接读面（F4）：fake 未实现（行为验收在真库）。
func (t *fakeTx) GetPendingOrgInvite(ctx context.Context, orgID int64, emailNormalized string) (*domain.OrgInvite, error) {
	return nil, errOrgOwnerFakeUnimplemented
}

func (t *fakeTx) OrgMemberEmailActive(ctx context.Context, orgID int64, emailNormalized string) (bool, error) {
	return false, errOrgOwnerFakeUnimplemented
}

// 邀请 accept 事务内的折叠邮箱账号集（F3）：fake 未实现（行为验收在真库）。
func (t *fakeTx) UsersByNormalizedEmail(ctx context.Context, emailNormalized string) ([]int64, error) {
	return nil, errOrgOwnerFakeUnimplemented
}
