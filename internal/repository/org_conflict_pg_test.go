// SPDX-License-Identifier: AGPL-3.0-or-later

package repository_test

// 组织写面的**冲突类错误**真库门禁（X2）：两个部分唯一索引与 FK 违反沿 raw SQL
// 直穿会让 handler 落 500（spec §9.1「冲突 = 409」）。这里区分两类断言：
//   - 仓储写方法 ⇒ ErrConflict（可执行的 409 语义）；
//   - 数据库结构约束本身（第二 owner 只能被部分唯一索引拒绝）⇒ PG 23505。
//     后者是**结构要求**不是错误映射契约：把 `org_members_one_owner` 删掉本用例
//     必红，而这正是它存在的理由（原 5 条 TestPGOrg* 都不覆盖该索引）。

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/repository"
)

// TestPGOrgForeignKeyViolationIsConflict 外键违反（23503）与唯一冲突一样是
// 「与当前持久状态冲突」而不是内部错误：仓储必须归一成 ErrConflict（409）。
// 两种可达面：请求体引用不存在的 user（service 校验后并发的删除竞态）与
// created_by 接线错误（actor 缺失 ⇒ 0 不是合法 user）。
func TestPGOrgForeignKeyViolationIsConflict(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()

	_, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, 9_999_999})
	require.ErrorIs(t, err, repository.ErrConflict, "成员列表引用不存在的 user ⇒ FK 23503 ⇒ ErrConflict（不是 500）")

	_, err = f.repos.CreateOrganization(ctx, "fk-bad-actor", 0)
	require.ErrorIs(t, err, repository.ErrConflict, "created_by 缺失（0）⇒ FK 23503 ⇒ ErrConflict（不是 500）")
}

// TestPGOrgOneOwnerUniqueIndex 一个组织同时只有一个 active owner 是**结构**约束
// （部分唯一索引 org_members_one_owner）：绕过替换算法直接写第二 owner 必须被拒。
func TestPGOrgOneOwnerUniqueIndex(t *testing.T) {
	f := newPGOrgFixture(t)
	ctx := context.Background()
	member := f.newUser(t, "org-second-owner@example.com")
	_, err := f.repos.ReplaceOrgMembers(ctx, f.org.ID, f.owner.ID, []int64{f.owner.ID, member.ID})
	require.NoError(t, err)

	conn := pgSharedConn(t)
	_, err = conn.Exec(ctx,
		`UPDATE public.org_members SET role = 'owner' WHERE org_id = $1 AND user_id = $2`,
		f.org.ID, member.ID)
	requirePGCode(t, err, "23505", "第二 active owner 必须被 org_members_one_owner 结构性拒绝")
}
