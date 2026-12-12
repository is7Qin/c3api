// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// fakestore_org_test.go 是组织政策轴（P1）的 store 替身 + 服务面用例。
//
// 替身只实现「服务面真的会用到」的语义：组织的读/建/改、成员与授予的**替换**。
// 替换写走 fakeTx 暂存（提交写回、回滚丢弃），与既有子面同构——服务层的校验错误
// 全部发生在事务之前，所以用例主要在断言「哪些输入被拒」与「替换后的列表」。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// fakeStoreOrgs 组织政策轴的替身状态（嵌入 fakeStore：方法是提升面）。
type fakeStoreOrgs struct {
	orgs       map[int64]*domain.Organization
	orgMembers map[int64][]*domain.OrgMember
	orgAssigns map[int64][]*domain.OrgGroupAssignment
	nextOrgID  int64
}

func (o *fakeStoreOrgs) ensure() {
	if o.orgs == nil {
		o.orgs = make(map[int64]*domain.Organization)
	}
	if o.orgMembers == nil {
		o.orgMembers = make(map[int64][]*domain.OrgMember)
	}
	if o.orgAssigns == nil {
		o.orgAssigns = make(map[int64][]*domain.OrgGroupAssignment)
	}
	if o.nextOrgID == 0 {
		o.nextOrgID = 1
	}
}

func (o *fakeStoreOrgs) ListOrganizations(ctx context.Context) ([]*domain.Organization, error) {
	out := make([]*domain.Organization, 0, len(o.orgs))
	for id := int64(1); id < o.nextOrgID; id++ {
		if org, ok := o.orgs[id]; ok {
			c := *org
			out = append(out, &c)
		}
	}
	return out, nil
}

func (o *fakeStoreOrgs) GetOrganization(ctx context.Context, id int64) (*domain.Organization, error) {
	org, ok := o.orgs[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	c := *org
	return &c, nil
}

func (o *fakeStoreOrgs) CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error) {
	o.ensure()
	org := &domain.Organization{ID: o.nextOrgID, Name: name, Status: domain.OrgStatusActive, CreatedBy: createdBy}
	o.nextOrgID++
	o.orgs[org.ID] = org
	c := *org
	return &c, nil
}

func (o *fakeStoreOrgs) PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error) {
	org, ok := o.orgs[id]
	if !ok {
		return nil, repository.ErrNotFound
	}
	if name != nil {
		org.Name = *name
	}
	if status != nil {
		org.Status = *status
	}
	c := *org
	return &c, nil
}

func (o *fakeStoreOrgs) ListOrgMembers(ctx context.Context, orgID int64) ([]*domain.OrgMember, error) {
	return cloneOrgMembers(o.orgMembers[orgID]), nil
}

func (o *fakeStoreOrgs) ListOrgGroupAssignments(ctx context.Context, orgID int64) ([]*domain.OrgGroupAssignment, error) {
	return cloneOrgAssigns(o.orgAssigns[orgID]), nil
}

// ListOrgGrantsForUser 语义 A 的唯一判据来源（active 成员 + active 组织 + 授予）：
// 替身按真实 SQL 的两个投影返回（可见性 = 行存在、价格 = 倍率非 nil）。
func (o *fakeStoreOrgs) ListOrgGrantsForUser(ctx context.Context, userID int64) ([]*domain.OrgGrantedGroup, error) {
	var out []*domain.OrgGrantedGroup
	for orgID, members := range o.orgMembers {
		org, ok := o.orgs[orgID]
		if !ok || org.Status != domain.OrgStatusActive {
			continue
		}
		active := false
		for _, m := range members {
			if m.UserID == userID && m.Status == domain.OrgMembershipStatusActive {
				active = true
				break
			}
		}
		if !active {
			continue
		}
		for _, a := range o.orgAssigns[orgID] {
			c := *a
			cp := c.PriceMultiplier
			if cp != nil {
				v := *cp
				cp = &v
			}
			out = append(out, &domain.OrgGrantedGroup{GroupID: a.GroupID, PriceMultiplier: cp})
		}
	}
	return out, nil
}

// GetGroupsByIDs 批量取组（语义 A union 用）。
func (f *fakeStore) GetGroupsByIDs(ctx context.Context, ids []int64) ([]*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Group, 0, len(ids))
	for _, id := range ids {
		if g, ok := f.groups[id]; ok {
			c := *g
			out = append(out, &c)
		}
	}
	return out, nil
}

// ReplaceOrgMembers 替身**只做整份替换**（输入顺序保留，便于用例断言「交给仓储
// 的顺序已排序」）：三步软移除/降 owner/upsert 的语义由 repository/org_pg_test.go
// 对真库验证——在这里复刻第二套算法，唯一后果是造出一个只断言复刻本身的用例
// （X11：旧 TestOrgReplaceMembersSemantics 已删）。
func (f *fakeTx) ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error) {
	f.ensureOrg()
	prev := make(map[int64]*domain.OrgMember, len(f.orgMembers[orgID]))
	for _, m := range f.orgMembers[orgID] {
		prev[m.UserID] = m
	}
	out := make([]*domain.OrgMember, 0, len(userIDs))
	for _, uid := range userIDs {
		role := domain.OrgRoleMember
		if uid == ownerUserID {
			role = domain.OrgRoleOwner
		}
		m := &domain.OrgMember{OrgID: orgID, UserID: uid, Role: role, Status: domain.OrgMembershipStatusActive}
		if old, ok := prev[uid]; ok {
			m.CreatedAt, m.UpdatedAt = old.CreatedAt, old.UpdatedAt
		}
		out = append(out, m)
	}
	f.orgMembers[orgID] = out
	return cloneOrgMembers(out), nil
}

// ReplaceOrgGroupAssignments fake 的替换语义：未列出的删除、目标行 upsert。
func (f *fakeTx) ReplaceOrgGroupAssignments(ctx context.Context, orgID int64, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error) {
	f.ensureOrg()
	out := make([]*domain.OrgGroupAssignment, 0, len(assigns))
	for _, a := range assigns {
		c := *a
		c.OrgID = orgID
		out = append(out, &c)
	}
	f.orgAssigns[orgID] = out
	return cloneOrgAssigns(out), nil
}

func (f *fakeTx) ensureOrg() {
	if f.orgMembers == nil {
		f.orgMembers = make(map[int64][]*domain.OrgMember)
	}
	if f.orgAssigns == nil {
		f.orgAssigns = make(map[int64][]*domain.OrgGroupAssignment)
	}
}

func cloneOrgMembers(in []*domain.OrgMember) []*domain.OrgMember {
	out := make([]*domain.OrgMember, 0, len(in))
	for _, m := range in {
		c := *m
		out = append(out, &c)
	}
	return out
}

func cloneOrgAssigns(in []*domain.OrgGroupAssignment) []*domain.OrgGroupAssignment {
	out := make([]*domain.OrgGroupAssignment, 0, len(in))
	for _, a := range in {
		c := *a
		out = append(out, &c)
	}
	return out
}

func cloneOrgMemberMap(in map[int64][]*domain.OrgMember) map[int64][]*domain.OrgMember {
	out := make(map[int64][]*domain.OrgMember, len(in))
	for k, v := range in {
		out[k] = cloneOrgMembers(v)
	}
	return out
}

func cloneOrgAssignMap(in map[int64][]*domain.OrgGroupAssignment) map[int64][]*domain.OrgGroupAssignment {
	out := make(map[int64][]*domain.OrgGroupAssignment, len(in))
	for k, v := range in {
		out[k] = cloneOrgAssigns(v)
	}
	return out
}

// --- 服务面用例 ---

// orgTestService 造一个带用户 1/2 + public 组 1 + private 组 2 的 Service 替身。
func orgTestService(t *testing.T) *Service {
	t.Helper()
	f := newFakeStore()
	f.users[1] = &domain.User{ID: 1, Email: "a@example.com"}
	f.users[2] = &domain.User{ID: 2, Email: "b@example.com"}
	f.groups[1] = &domain.Group{ID: 1, Name: "g1", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000}
	f.groups[2] = &domain.Group{ID: 2, Name: "g2", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 15000}
	return &Service{store: f, inv: &invRecorder{}, log: nil}
}

// TestOrgReplaceMembersValidation 成员替换的写面校验矩阵（全部在事务之前拒绝）。
func TestOrgReplaceMembersValidation(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	// owner 必填且在列表内
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 0, []int64{1})
	require.ErrorIs(t, err, ErrInvalidInput, "owner 缺省 ⇒ 400")
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 9, []int64{1})
	require.ErrorIs(t, err, ErrInvalidInput, "owner 不在 members 里 ⇒ 400")
	// 空列表
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 1, nil)
	require.ErrorIs(t, err, ErrInvalidInput, "空成员列表 ⇒ 400")
	// 上限 100
	tooMany := make([]int64, 0, orgMaxMembers+1)
	for i := 1; i <= orgMaxMembers+1; i++ {
		tooMany = append(tooMany, int64(i))
	}
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 1, tooMany)
	require.ErrorIs(t, err, ErrInvalidInput, ">100 成员 ⇒ 400")
	// 不存在的用户
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 1, []int64{1, 42})
	require.ErrorIs(t, err, ErrInvalidInput, "不存在的 user id ⇒ 400")
	// 组织不存在
	_, err = s.ReplaceOrgMembers(ctx, 99, 1, []int64{1})
	require.ErrorIs(t, err, ErrNotFound, "组织不存在 ⇒ 404")
}

// TestOrgReplaceGroupAssignmentsValidation 授予替换的写面校验矩阵。
func TestOrgReplaceGroupAssignmentsValidation(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	neg := -1
	over := orgMultiplierMax + 1
	cases := []struct {
		name string
		in   []*domain.OrgGroupAssignment
	}{
		{"倍率负数", []*domain.OrgGroupAssignment{{GroupID: 1, PriceMultiplier: &neg}}},
		{"倍率超上限", []*domain.OrgGroupAssignment{{GroupID: 1, PriceMultiplier: &over}}},
		{"不存在的组", []*domain.OrgGroupAssignment{{GroupID: 42}}},
		{"非法组 id", []*domain.OrgGroupAssignment{{GroupID: 0}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.ReplaceOrgGroupAssignments(ctx, org.ID, c.in)
			require.ErrorIs(t, err, ErrInvalidInput)
		})
	}
	tooMany := make([]*domain.OrgGroupAssignment, 0, orgMaxGroups+1)
	for i := 0; i <= orgMaxGroups; i++ {
		tooMany = append(tooMany, &domain.OrgGroupAssignment{GroupID: int64(i + 1)})
	}
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, tooMany)
	require.ErrorIs(t, err, ErrInvalidInput, ">100 授予 ⇒ 400")
}

// TestOrgReplaceGroupAssignmentsSemantics 授予替换：去重、nil = 授予不改价、0 = 免费。
func TestOrgReplaceGroupAssignmentsSemantics(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	free := 0
	post, err := s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{
		{GroupID: 1}, {GroupID: 2, PriceMultiplier: &free}, {GroupID: 2, PriceMultiplier: &free},
	})
	require.NoError(t, err)
	require.Len(t, post, 2, "重复 group_id 去重")
	for _, a := range post {
		require.Equal(t, org.ID, a.OrgID, "org_id 由路径决定，不接受请求体")
		if a.GroupID == 1 {
			require.Nil(t, a.PriceMultiplier, "nil = 授予但不改价")
		} else {
			require.NotNil(t, a.PriceMultiplier)
			require.Zero(t, *a.PriceMultiplier, "0 = 该组对组织成员免费")
		}
	}

	// 空数组 = 清空
	post, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, nil)
	require.NoError(t, err)
	require.Empty(t, post)
}

// TestOrgPatchValidation 改名/禁停校验：非法状态与空名 400；no-op 回显不写库。
func TestOrgPatchValidation(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	bad := domain.OrgStatus("nope")
	_, err = s.PatchOrganization(ctx, org.ID, nil, &bad)
	require.ErrorIs(t, err, ErrInvalidInput)
	empty := "   "
	_, err = s.PatchOrganization(ctx, org.ID, &empty, nil)
	require.ErrorIs(t, err, ErrInvalidInput)

	got, err := s.PatchOrganization(ctx, org.ID, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "acme", got.Name, "no-op PATCH 回显当前行")

	disabled := domain.OrgStatusDisabled
	got, err = s.PatchOrganization(ctx, org.ID, nil, &disabled)
	require.NoError(t, err)
	require.Equal(t, domain.OrgStatusDisabled, got.Status)
}

// TestOrgCreateValidation 名字边界：空名/超 64 字符 400。
func TestOrgCreateValidation(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	_, err := s.CreateOrganization(ctx, "  ", 0)
	require.ErrorIs(t, err, ErrInvalidInput)
	long := make([]rune, 65)
	for i := range long {
		long[i] = 'x'
	}
	_, err = s.CreateOrganization(ctx, string(long), 0)
	require.ErrorIs(t, err, ErrInvalidInput)
}

// TestOrgReplaceMembersSortedInput 替换写的成员列表在**入口**按 user_id 排序后
// 才交给仓储（X4：并发会话必须按同一全序加锁，否则反序会 ABBA 死锁）。替身按
// 收到的顺序回显 active 成员，因此回显顺序就是交给仓储的顺序。
func TestOrgReplaceMembersSortedInput(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	// owner_user_id=2（较大），输入刻意降序。
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 2, []int64{2, 1})
	require.NoError(t, err)
	got, err := s.store.ListOrgMembers(ctx, org.ID)
	require.NoError(t, err)
	ids := make([]int64, 0, len(got))
	for _, m := range got {
		if m.Status == domain.OrgMembershipStatusActive {
			ids = append(ids, m.UserID)
		}
	}
	require.Equal(t, []int64{1, 2}, ids, "交给仓储的成员顺序必须升序（反序 ⇒ 死锁窗）")
}

// TestOrgReplaceGroupAssignmentsSortedInput 同上：组织授予按 group_id 排序。
func TestOrgReplaceGroupAssignmentsSortedInput(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: 2}, {GroupID: 1}})
	require.NoError(t, err)
	got, err := s.store.ListOrgGroupAssignments(ctx, org.ID)
	require.NoError(t, err)
	ids := make([]int64, 0, len(got))
	for _, a := range got {
		ids = append(ids, a.GroupID)
	}
	require.Equal(t, []int64{1, 2}, ids, "交给仓储的授予顺序必须按 group_id 升序（反序 ⇒ 死锁窗）")
}
