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
	// 组织资金轴（P3）：钱包 / 台账 / 成员资金事实（方法见
	// fakestore_org_funds_test.go；事务暂存见 fakeTx 同名三字段）。
	orgWallets     map[int64]*domain.OrgWallet
	orgLedger      map[int64][]*domain.OrgBalanceLog
	orgFundMembers map[int64]map[int64]*domain.OrgFundMember
	// 组织报表轴（P5）：对账事实 + 组织×分组×小时桶（方法见
	// fakestore_org_report_test.go）。组织/模型的用量桶复用 fakeStore.entityStats
	// （entity_type='org' / 'key'）——与真实读面同源，不另造一份 `map[org]daily`
	// 的平行事实（那会让「桶读面」与「日报表」在 fake 里分叉）。
	orgWalletFacts map[int64]*domain.OrgWalletFacts
	orgGroupHourly []*domain.OrgGroupHourlyBucket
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

func (o *fakeStoreOrgs) ListOrganizationsPage(ctx context.Context, search string, status *domain.OrgStatus, limit, offset int) ([]*domain.Organization, int64, error) {
	out := make([]*domain.Organization, 0, len(o.orgs))
	for id := int64(1); id < o.nextOrgID; id++ {
		if org, ok := o.orgs[id]; ok {
			c := *org
			out = append(out, &c)
		}
	}
	return out, int64(len(out)), nil
}

// CreateOrganizationForOwner 自建组织替身（org-admin-completeness S1）：只表达
// 「无成员资格时建成功」这一条形状；唯一索引判据（409）与四表原子性在真库用例
// （repository/service 的 PG 测试）里断言——fake 不模拟部分唯一索引。
func (o *fakeStoreOrgs) CreateOrganizationForOwner(ctx context.Context, name string, ownerUserID int64) (*domain.Organization, error) {
	o.ensure()
	org := &domain.Organization{ID: o.nextOrgID, Name: name, Status: domain.OrgStatusActive, CreatedBy: ownerUserID}
	o.nextOrgID++
	o.orgs[org.ID] = org
	c := *org
	return &c, nil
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
	// 上限 100（需求字面量：spec §9.2 冻结形状；不引用实现常量，常量漂移时本断言仍守需求）
	tooMany := make([]int64, 0, 101)
	for i := 1; i <= 101; i++ {
		tooMany = append(tooMany, int64(i))
	}
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 1, tooMany)
	require.ErrorIs(t, err, ErrInvalidInput, "101 名成员 ⇒ 400")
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
	over := 100001 // 倍率上界 = 100000 万分数（需求字面量，不引用实现常量）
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
	tooMany := make([]*domain.OrgGroupAssignment, 0, 101)
	for i := 0; i <= 100; i++ {
		tooMany = append(tooMany, &domain.OrgGroupAssignment{GroupID: int64(i + 1)})
	}
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, tooMany)
	require.ErrorIs(t, err, ErrInvalidInput, "101 条授予 ⇒ 400")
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

// TestOrgReplaceBoundsByRequirement 上下界按**需求字面量**断言（Y2 / R5 G8）：
// 成员恰好 100 名可写入、101 名拒绝；授予恰好 100 条可写入、101 条拒绝；倍率恰好
// 100000 可写入、100001 拒绝（万分数 = ×10 的上界）。不引用实现常量——常量漂移时
// 本用例仍按需求判定（R5：旧断言是「自指」）。
func TestOrgReplaceBoundsByRequirement(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	f := s.store.(*fakeStore)
	// 100 个用户 + 组织
	for i := int64(1); i <= 100; i++ {
		f.users[i] = &domain.User{ID: i, Email: "u" + string(rune('0'+i%10)) + "@example.com"}
	}
	org, err := s.CreateOrganization(ctx, "acme", 1)
	require.NoError(t, err)
	// 成员上界：恰好 100 名可写。
	ids100 := make([]int64, 0, 100)
	for i := int64(1); i <= 100; i++ {
		ids100 = append(ids100, i)
	}
	post, err := s.ReplaceOrgMembers(ctx, org.ID, 1, ids100)
	require.NoError(t, err, "恰好 100 名成员是允许的（上界含端点）")
	active := 0
	for _, m := range post {
		if m.Status == domain.OrgMembershipStatusActive {
			active++
		}
	}
	require.Equal(t, 100, active)
	// 101 名（第 101 个用户存在）⇒ 400。
	f.users[101] = &domain.User{ID: 101, Email: "u101@example.com"}
	ids101 := append(append([]int64{}, ids100...), 101)
	_, err = s.ReplaceOrgMembers(ctx, org.ID, 1, ids101)
	require.ErrorIs(t, err, ErrInvalidInput, "101 名成员超过上界 ⇒ 400")

	// 授予上界：100 个组；100 条可写、101 条拒绝。
	for i := int64(1); i <= 101; i++ {
		f.groups[i] = &domain.Group{ID: i, Name: "g", Visibility: domain.GroupVisibilityPublic, PriceMultiplier: 10000}
	}
	assigns100 := make([]*domain.OrgGroupAssignment, 0, 100)
	for i := int64(1); i <= 100; i++ {
		assigns100 = append(assigns100, &domain.OrgGroupAssignment{GroupID: i})
	}
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, assigns100)
	require.NoError(t, err, "恰好 100 条授予是允许的（上界含端点）")
	assigns101 := append(append([]*domain.OrgGroupAssignment{}, assigns100...), &domain.OrgGroupAssignment{GroupID: 101})
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, assigns101)
	require.ErrorIs(t, err, ErrInvalidInput, "101 条授予超过上界 ⇒ 400")

	// 倍率上界（万分数）：100000 允许、100001 拒绝、负数拒绝。
	maxMult := 100000
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: 1, PriceMultiplier: &maxMult}})
	require.NoError(t, err, "倍率上界 100000（=×10）含端点")
	overMult := 100001
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: 1, PriceMultiplier: &overMult}})
	require.ErrorIs(t, err, ErrInvalidInput, "100001 > 上界 ⇒ 400")
	negMult := -1
	_, err = s.ReplaceOrgGroupAssignments(ctx, org.ID, []*domain.OrgGroupAssignment{{GroupID: 1, PriceMultiplier: &negMult}})
	require.ErrorIs(t, err, ErrInvalidInput, "负数倍率 ⇒ 400")
}

// TestOrgCheckGroupEligibleSemanticsA 语义 A **可用性**（Y2 / R5 G4）：组织授予的私有
// 组对成员可用（checkGroupEligible 是 key 创建/更新时的唯一资格判据）。非成员、disabled
// 组织、无授予都不通过。
func TestOrgCheckGroupEligibleSemanticsA(t *testing.T) {
	ctx := context.Background()
	f := newFakeStore()
	f.users[1] = &domain.User{ID: 1, Email: "member@example.com"}
	f.groups[2] = &domain.Group{ID: 2, Name: "private-g", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000}
	f.ensure()
	f.orgs[7] = &domain.Organization{ID: 7, Name: "acme", Status: domain.OrgStatusActive}
	f.orgMembers[7] = []*domain.OrgMember{{OrgID: 7, UserID: 1, Role: domain.OrgRoleMember, Status: domain.OrgMembershipStatusActive}}
	f.orgAssigns[7] = []*domain.OrgGroupAssignment{{GroupID: 2}}
	s := &Service{store: f, inv: &invRecorder{}, log: nil}

	g, sub, err := s.checkGroupEligible(ctx, 1, 2)
	require.NoError(t, err, "组织授予的私有组对成员可用（语义 A）")
	require.Equal(t, int64(2), g.ID)
	require.Nil(t, sub, "该用户没有订阅 ⇒ 订阅行为 nil（并发 floor 不生效）")

	// 非成员不可用
	f.users[9] = &domain.User{ID: 9, Email: "outsider@example.com"}
	_, _, err = s.checkGroupEligible(ctx, 9, 2)
	require.ErrorIs(t, err, ErrGroupNotEligible, "非成员不可用")

	// disabled 组织 ⇒ 授予不算
	f.orgs[7].Status = domain.OrgStatusDisabled
	_, _, err = s.checkGroupEligible(ctx, 1, 2)
	require.ErrorIs(t, err, ErrGroupNotEligible, "组织 disabled ⇒ 授予不算")

	// 无授予（active 组织但该组未被授予）⇒ 不可用
	f.orgs[7].Status = domain.OrgStatusActive
	f.orgAssigns[7] = nil
	_, _, err = s.checkGroupEligible(ctx, 1, 2)
	require.ErrorIs(t, err, ErrGroupNotEligible, "无组织授予 ⇒ 私有组不可用")
}

// TestOrgReplaceMembersDedupe 成员去重（Y2/R5）：重复 id 是集合语义而非错误，且交给
// 仓储的是去重后的集合（与排序后的顺序断言互补）。
func TestOrgReplaceMembersDedupe(t *testing.T) {
	ctx := context.Background()
	s := orgTestService(t)
	org, err := s.CreateOrganization(ctx, "acme", 0)
	require.NoError(t, err)

	_, err = s.ReplaceOrgMembers(ctx, org.ID, 2, []int64{2, 1, 2, 1})
	require.NoError(t, err, "重复 id 去重后合法")
	got, ok := s.store.(*fakeStore)
	require.True(t, ok)
	members, err := got.ListOrgMembers(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, members, 2, "重复 id 不得在仓储面产生多行")
}
