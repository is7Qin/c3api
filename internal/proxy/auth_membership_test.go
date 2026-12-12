// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// proxy.Auth 的 membership 快照**装载 / 发布 seam**（P4 设计评审 D2 / §7.3-③）。
//
// # 为什么这条缝必须有自己的测试
//
// P4 的 owner-only 授权读面（auth.RequireOrgOwner）在生产上的唯一数据源是
// `proxy.Auth.Reload` 里的两步：org loader 的装载（proxy/auth.go:140-150）与
// `a.orgMembers.Store(orgFacts)` 的发布（proxy/auth.go:167-169）。而
// internal/server/org_routes_pg_test.go 用的是自己手工灌的
// `auth.MembershipSnapshot` 替身——**绕过**了这条生产路径。于是：删掉那段 Store
// 后生产 owner 面对所有 owner 返回 404（fail-closed 的静默故障），而全部现有测试
// 仍然绿。这就是 P4 设计评审 §1.3 记的「未测的生产接缝」。
//
// 本文件从两端把这条缝钉住：
//
//  1. 纯单测（无 PG）：装载成功 ⇒ 快照发布（owner 放行 / 同组织 member 404 / 非成员
//     404）；装载失败 ⇒ Reload 返回错误且**保留上一份成功视图**；nil loader（非组织
//     部署）⇒ Reload 成功但 OrgMembership 恒 false、owner 面 404（fail-closed，不
//     panic、不放行）。断言全部**经真实中间件链** RequireIdentity → RequireOrgOwner，
//     不是直接读快照字段。
//  2. 真库用例：真实 `repository.LoadOrgMemberships`（active/removed 过滤在 SQL 里）+
//     真实 `NewAuthWithMembership` 构造路径 ⇒ 软删成员在下一次 Reload 后失去 owner
//     面可达性，owner 仍在。
//
// 变异锚：删掉 `a.orgMembers.Store(orgFacts)`（proxy/auth.go:167-169）⇒ 前两条用例红
// （纯单测里 owner/member 的 200/404 全变成 404；真库用例同理）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// 纯单测用固定 id：owner=1 / member=2 / outsider=3 / 后加的 owner=4。
const (
	msUserOwner    int64 = 1
	msUserMember   int64 = 2
	msUserOutsider int64 = 3
	msUserLater    int64 = 4
	msOrgID        int64 = 9
)

// fakeOrgMembershipLoader 可编程 membership loader：facts / err 可在两次 Reload
// 之间切换——用来区分「发布新视图」「失败保留旧视图」两种语义（生产实现是
// repository.OrgRepo.LoadOrgMemberships）。
type fakeOrgMembershipLoader struct {
	facts []domain.OrgMembershipFact
	err   error
	calls int
}

func (f *fakeOrgMembershipLoader) LoadOrgMemberships(context.Context) ([]domain.OrgMembershipFact, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]domain.OrgMembershipFact(nil), f.facts...), nil
}

// msUsers 四个 active 用户快照（RequireIdentity 的 JWT 分支判 status/token_version；
// 本用例恒 ver=0）。
func msUsers() map[int64]domain.UserSnapshot {
	sn := func() domain.UserSnapshot {
		return domain.UserSnapshot{Status: domain.UserStatusActive, Role: domain.RoleUser}
	}
	return map[int64]domain.UserSnapshot{
		msUserOwner: sn(), msUserMember: sn(), msUserOutsider: sn(), msUserLater: sn(),
	}
}

// msChain 生产形态的中间件链（与 handler/org.Router 的 Use 链同序）：
// RequireIdentity（JWT：验签 + 用户快照 status/ver）→ RequireOrgOwner（owner-only）。
// 放行时回传 OrgScope 里的 org id（证明存进 ctx 的作用域不是零值）。
func msChain(a *Auth, iss *auth.Issuer) http.Handler {
	return auth.RequireIdentity(iss, a)(auth.RequireOrgOwner(a)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope, ok := auth.OrgScopeFrom(r.Context())
		if !ok {
			http.Error(w, "no org scope", http.StatusInternalServerError)
			return
		}
		orgID, _ := scope.OrgID()
		w.Header().Set("X-Org-Id", strconv.FormatInt(orgID, 10))
		w.WriteHeader(http.StatusOK)
	})))
}

// msToken 签发 ver=0 的 JWT（与 msUsers 的 TokenVersion 一致）。
func msToken(t *testing.T, iss *auth.Issuer, userID int64) string {
	t.Helper()
	tok, err := iss.Issue(userID, "u"+strconv.FormatInt(userID, 10)+"@example.com", string(domain.RoleUser), 0)
	require.NoError(t, err)
	return tok
}

// msDo 发一条带 Bearer 的 owner 面请求（路径只是路由形状；本用例只到中间件）。
func msDo(t *testing.T, h http.Handler, token string) (code int, orgID string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/user/org", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Header().Get("X-Org-Id")
}

// TestAuthMembershipLoadPublishesSnapshot 装载成功 ⇒ 快照随 Reload 发布，且发布的是
// **整表替换**（软删/新增在下一次 Reload 生效），不是增量叠加。
func TestAuthMembershipLoadPublishesSnapshot(t *testing.T) {
	loader := &fakeOrgMembershipLoader{facts: []domain.OrgMembershipFact{
		{UserID: msUserOwner, OrgID: msOrgID, Role: domain.OrgRoleOwner},
		{UserID: msUserMember, OrgID: msOrgID, Role: domain.OrgRoleMember},
	}}
	a := NewAuthWithMembership(
		noopKeyLoader{keys: map[string]domain.KeyMeta{}},
		noopUserLoader{users: msUsers()}, nil, loader, nil, true)
	iss := auth.NewIssuer("org-membership-seam")
	chain := msChain(a, iss)
	require.NoError(t, a.Reload(context.Background()))

	// owner：RequireOrgOwner 放行，org id 来自**装载出来的**快照。
	code, orgID := msDo(t, chain, msToken(t, iss, msUserOwner))
	require.Equal(t, http.StatusOK, code, "owner 必须放行（删除 Store 后这里变 404）")
	require.Equal(t, strconv.FormatInt(msOrgID, 10), orgID, "OrgScope 的 org id 必须来自装载的 membership 事实")

	// 同组织 member：404（发布的是真实 role，不是「有 org 就放行」）。
	code, _ = msDo(t, chain, msToken(t, iss, msUserMember))
	require.Equal(t, http.StatusNotFound, code, "同组织非 owner 必须 404（整组 owner 门）")

	// 非成员：404（fail-closed）。
	code, _ = msDo(t, chain, msToken(t, iss, msUserOutsider))
	require.Equal(t, http.StatusNotFound, code)

	// 逐字段断言发布值（role/org id）。
	m, ok := a.OrgMembership(msUserOwner)
	require.True(t, ok)
	require.Equal(t, msOrgID, m.OrgID)
	require.Equal(t, domain.OrgRoleOwner, m.Role)
	m, ok = a.OrgMembership(msUserMember)
	require.True(t, ok)
	require.Equal(t, domain.OrgRoleMember, m.Role, "发布的是快照里的 role，不是恒 owner")
	_, ok = a.OrgMembership(msUserOutsider)
	require.False(t, ok)

	// 第二次 Reload：member 被软删（production loader 的 `status='active'` 过滤会让
	// 它不在 facts 里）、later 成为 owner ⇒ 整表替换，旧成员资格必须消失。
	loader.facts = []domain.OrgMembershipFact{
		{UserID: msUserOwner, OrgID: msOrgID, Role: domain.OrgRoleOwner},
		{UserID: msUserLater, OrgID: msOrgID, Role: domain.OrgRoleOwner},
	}
	require.NoError(t, a.Reload(context.Background()))
	code, _ = msDo(t, chain, msToken(t, iss, msUserOwner))
	require.Equal(t, http.StatusOK, code, "保留的 owner 必须仍放行")
	code, _ = msDo(t, chain, msToken(t, iss, msUserMember))
	require.Equal(t, http.StatusNotFound, code, "从装载集消失的成员必须在下一次 Reload 后失去 owner 面（整表替换）")
	code, orgID = msDo(t, chain, msToken(t, iss, msUserLater))
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, strconv.FormatInt(msOrgID, 10), orgID)
}

// TestAuthMembershipLoadFailureKeepsPreviousSnapshot 装载失败 ⇒ Reload 返回错误
// （不是静默）且**保留上一份成功视图**——fail-closed 的旧值，绝不把快照清空成
// 「没有组织」（清空会让所有 owner 立即 404，比 stale 更糟）。
func TestAuthMembershipLoadFailureKeepsPreviousSnapshot(t *testing.T) {
	loader := &fakeOrgMembershipLoader{facts: []domain.OrgMembershipFact{
		{UserID: msUserOwner, OrgID: msOrgID, Role: domain.OrgRoleOwner},
	}}
	a := NewAuthWithMembership(
		noopKeyLoader{keys: map[string]domain.KeyMeta{}},
		noopUserLoader{users: msUsers()}, nil, loader, nil, true)
	iss := auth.NewIssuer("org-membership-seam")
	chain := msChain(a, iss)
	require.NoError(t, a.Reload(context.Background()))
	code, _ := msDo(t, chain, msToken(t, iss, msUserOwner))
	require.Equal(t, http.StatusOK, code)

	loader.err = errors.New("pg: connection refused")
	require.Error(t, a.Reload(context.Background()), "membership 装载失败必须让 Reload 返回错误（否则失败完全不可见）")

	// 旧视图仍在：owner 继续放行（口径 = 保留到下一次成功 reload）。
	code, _ = msDo(t, chain, msToken(t, iss, msUserOwner))
	require.Equal(t, http.StatusOK, code, "装载失败不得清空快照（保留旧视图 = fail-closed 的旧值）")
	m, ok := a.OrgMembership(msUserOwner)
	require.True(t, ok)
	require.Equal(t, msOrgID, m.OrgID)

	// 恢复后 reload：新视图生效（不是把失败的那次当成「已装载」）。
	loader.err = nil
	loader.facts = []domain.OrgMembershipFact{
		{UserID: msUserOwner, OrgID: 77, Role: domain.OrgRoleOwner},
	}
	require.NoError(t, a.Reload(context.Background()))
	m, ok = a.OrgMembership(msUserOwner)
	require.True(t, ok)
	require.Equal(t, int64(77), m.OrgID, "恢复后的装载必须发布新视图")
}

// TestAuthMembershipNilLoaderFailClosed nil loader（非组织部署 / 未装配）⇒ Reload
// 成功但 OrgMembership 恒 false；owner 面 404（不是 500、不是 panic、不是放行）。
func TestAuthMembershipNilLoaderFailClosed(t *testing.T) {
	a := NewAuth(
		noopKeyLoader{keys: map[string]domain.KeyMeta{}},
		noopUserLoader{users: msUsers()}, nil, nil, true)
	iss := auth.NewIssuer("org-membership-seam")
	require.NoError(t, a.Reload(context.Background()), "nil loader 不是错误（非组织部署零额外装载）")

	_, ok := a.OrgMembership(msUserOwner)
	require.False(t, ok, "nil loader ⇒ 恒 false（fail-closed）")

	// 经真实中间件链：即使是有身份的有效用户，也必须 404。
	chain := msChain(a, iss)
	code, _ := msDo(t, chain, msToken(t, iss, msUserOwner))
	require.Equal(t, http.StatusNotFound, code, "快照未装配必须 404（不是 500/panic/放行）")

	// 未登录仍是 401（RequireIdentity 在授权之前；契约不变）。
	code, _ = msDo(t, chain, "")
	require.Equal(t, http.StatusUnauthorized, code)
}

// TestPGOrgAuthMembershipLoaderFiltersActiveRemoved 真库 + 真构造路径：
// repository.LoadOrgMemberships 的 `status='active'` 过滤与 Proxy.Auth 的发布连起来
// 是生产语义（纯单测的 fake loader 只表达契约，不证明 SQL 过滤）。
func TestPGOrgAuthMembershipLoaderFiltersActiveRemoved(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.New(entsql.OpenDB(dialect.Postgres, db), false)
	require.NoError(t, err)

	newUser := func(email string) *domain.User {
		u, err := repos.CreateUser(ctx, &domain.User{
			Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		return u
	}
	owner := newUser("auth-membership-owner@example.com")
	member := newUser("auth-membership-member@example.com")
	outsider := newUser("auth-membership-outsider@example.com")
	org, err := repos.CreateOrganization(ctx, "auth-membership", owner.ID)
	require.NoError(t, err)
	_, err = repos.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, member.ID})
	require.NoError(t, err)

	// 生产构造路径：org loader = repos.Orgs（repository.OrgRepo）。
	a := NewAuthWithMembership(
		noopKeyLoader{keys: map[string]domain.KeyMeta{}},
		noopUserLoader{users: map[int64]domain.UserSnapshot{
			owner.ID:    {Status: domain.UserStatusActive, Role: domain.RoleUser},
			member.ID:   {Status: domain.UserStatusActive, Role: domain.RoleUser},
			outsider.ID: {Status: domain.UserStatusActive, Role: domain.RoleUser},
		}}, nil, repos.Orgs, nil, true)
	require.NoError(t, a.Reload(ctx))

	// active 事实全部装载，role 逐字段正确。
	m, ok := a.OrgMembership(owner.ID)
	require.True(t, ok)
	require.Equal(t, org.ID, m.OrgID)
	require.Equal(t, domain.OrgRoleOwner, m.Role)
	m, ok = a.OrgMembership(member.ID)
	require.True(t, ok)
	require.Equal(t, domain.OrgRoleMember, m.Role)
	_, ok = a.OrgMembership(outsider.ID)
	require.False(t, ok, "非成员不得出现在授权快照里")

	// 软删 member（替换写 = 不在列表的行置 status='removed'）：物理行仍在，但 active
	// 过滤必须让下一次 Reload 的快照不再包含它。
	_, err = repos.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID})
	require.NoError(t, err)
	var activeRows, removedRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE status = 'active'), count(*) FILTER (WHERE status = 'removed')
		   FROM org_members WHERE org_id = $1 AND user_id = $2`, org.ID, member.ID).Scan(&activeRows, &removedRows))
	require.Zero(t, activeRows)
	require.Equal(t, 1, removedRows, "软删是 status='removed'（行保留）——过滤必须发生在装载 SQL")

	require.NoError(t, a.Reload(ctx))
	_, ok = a.OrgMembership(member.ID)
	require.False(t, ok, "removed 成员必须被 active 过滤掉（下一次 Reload 后 owner 面 404）")
	m, ok = a.OrgMembership(owner.ID)
	require.True(t, ok, "owner 不因他人软删而丢失")
	require.Equal(t, domain.OrgRoleOwner, m.Role)
}
