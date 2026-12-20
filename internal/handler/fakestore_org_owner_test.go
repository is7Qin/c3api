// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// handler 侧 fakeStore 的 P4 owner 面占位（让 *fakeStore 继续满足 service.Store）。
//
// 与 service 侧同纪律：P4 的行为验收在**真库**（owner 面端点用 httptest + 真
// service/repository 的 PG 用例覆盖路由与 404 语义），handler 单测只在这里满足
// 接口形状——不复制一套内存锁序/双分录语义（那会是第三套实现）。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

func (f *fakeStore) GetOrgOwnerSummary(ctx context.Context, orgID int64) (*domain.OrgOwnerSummary, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) ListOrgRoster(ctx context.Context, orgID int64, q string, limit, offset int) ([]*domain.OrgRosterMember, int64, error) {
	return nil, 0, nil
}

// ListOrgAudit 组织审计（org-admin-completeness S3）：纯接口形状，行为验收在真库。
func (f *fakeStore) ListOrgAudit(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgAuditEntry, error) {
	return nil, nil
}

func (f *fakeStore) ListOrgTransferLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error) {
	return nil, nil
}

func (f *fakeStore) GetMyOrgMembership(ctx context.Context, userID int64) (*domain.MyOrgMembership, error) {
	return nil, repository.ErrNotFound
}

// ActiveOrgMembership 成员自退的前置读（S2）：纯接口形状，行为验收在真库。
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

// GetOrgInviteRef 邀请定位投影（S1 的 `{id}` 分支）：纯接口形状，行为验收在真库。
func (f *fakeStore) GetOrgInviteRef(ctx context.Context, inviteID int64) (*domain.OrgInviteRef, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) GetOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

// --- P5 报表读面占位（handler 的 fakeStore 只满足接口形状；桶读面行为验收在真库
// service/repository 用例里，handler 层另有 organization_reports_test.go 的契约搬运） ---

func (f *fakeStore) GetOrgWalletFacts(ctx context.Context, orgID int64) (*domain.OrgWalletFacts, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) OrgUsageByDayAndModel(ctx context.Context, orgID int64, from, to time.Time, model string) ([]domain.OrgUsageDay, []domain.OrgUsageModel, error) {
	return nil, nil, nil
}

func (f *fakeStore) OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	return nil, nil, domain.OrgUsageGroupWindow{}, nil
}

func (f *fakeStore) UserKeyUsageByDayAndKey(ctx context.Context, keyIDs []int64, from, to time.Time, model string) ([]domain.UserKeyUsageDay, []domain.UserKeyUsage, error) {
	return nil, nil, nil
}

// --- handler fakeTx 的 P4 TxStore 占位（同 service 侧纪律：行为验收在真库） ---

func (t *fakeTx) LockOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) LockOrganizationKeyShare(ctx context.Context, orgID int64) error {
	return repository.ErrNotFound
}

func (t *fakeTx) LockOrgOwner(ctx context.Context, orgID, userID int64) error {
	return repository.ErrNotFound
}

func (t *fakeTx) LockOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) TransferOrgFunds(ctx context.Context, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error) {
	return nil, repository.ErrConflict
}

func (t *fakeTx) RemoveOrgMember(ctx context.Context, orgID, targetUserID, actorID int64) (*domain.OrgMember, error) {
	return nil, repository.ErrNotFound
}

// LeaveOrgMember 成员自退（S2）：纯接口形状，行为验收在真库。
func (t *fakeTx) LeaveOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) InsertOrgAudit(ctx context.Context, e *domain.OrgAuditEntry) error {
	return nil
}

func (t *fakeTx) PatchOrganizationAudited(ctx context.Context, orgID int64, name string, actorID int64, action domain.OrgAuditAction) (*domain.Organization, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) CreateOrgInvite(ctx context.Context, orgID int64, emailNormalized, tokenHash string, invitedBy int64, expiresAt time.Time) (*domain.OrgInvite, error) {
	return nil, repository.ErrConflict
}

func (t *fakeTx) ResendOrgInvite(ctx context.Context, orgID, inviteID int64, tokenHash string, expiresAt time.Time) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) RevokeOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) LockOrgInviteByToken(ctx context.Context, orgID int64, tokenHash string) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) MarkOrgInviteStatus(ctx context.Context, orgID, inviteID int64, status domain.OrgInviteStatus) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) AcceptOrgInviteMembership(ctx context.Context, orgID, inviteID, userID int64) (*domain.OrgMember, error) {
	return nil, repository.ErrNotFound
}

// 邀请创建的事务内同连接读面（F4）：handler 不转发邀请写，纯接口形状。
func (t *fakeTx) GetPendingOrgInvite(ctx context.Context, orgID int64, emailNormalized string) (*domain.OrgInvite, error) {
	return nil, repository.ErrNotFound
}

func (t *fakeTx) OrgMemberEmailActive(ctx context.Context, orgID int64, emailNormalized string) (bool, error) {
	return false, nil
}

// 邀请 accept 事务内的折叠邮箱账号集（F3）：handler 不转发邀请写，纯接口形状。
func (t *fakeTx) UsersByNormalizedEmail(ctx context.Context, emailNormalized string) ([]int64, error) {
	return nil, repository.ErrNotFound
}
