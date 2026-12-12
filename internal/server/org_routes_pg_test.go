// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package server

// P4 owner 面的**真实 server.NewServer 路由矩阵**（裁决 P1/P2-2、复验 F1/F8/F10）。
//
// # 为什么必须是 server 级而不是 handler 级
//
// `internal/handler/org/router_test.go` 直接调 `orgapi.Router(...)`，绕过了
// `server.NewServer` 的挂载层——P4 裁决实测：只挂 `/api/user/org/*` 时精确路径
// `/api/user/org` 落进 `/api/user/*` 的 user handler ⇒ 纯文本 404，而 router_test
// 全绿。所以本用例的装配是**生产形态**：
//
//	server.NewServer{OrgHandler: orgapi.Router(真实 *service.Service, 真实 auth
//	链路), UserHandler: userapi.Router(同一 svc)} → httptest 请求
//
// 服务层/仓储/审计全部走**真库**（pgtest 每用例克隆私有库），因此 200 分支是
// 端到端断言，不是 stub 回显。
//
// # 矩阵（F1/F8）
//
//   - owner：GET/PATCH /api/user/org、GET /api/user/org/members、
//     GET /api/user/org/ledger、GET /api/user/me/org ⇒ 200；
//   - 非 owner：org 面 5 类路径 ⇒ 404（member 是「同组织但非 owner」，
//     这是 OrgScope 的唯一 404 判据）；`/api/user/me/org` 用**非成员** ⇒ 404
//     （本人面按自己的行匹配，非成员与不存在同构）；
//   - 未登录（无 Authorization）⇒ 401（`RequireIdentity` 契约）。
//
// F10 的字段白名单在 me/org 的 200 分支上直接断言 **JSON 键集恰为 5 个**。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	orgapi "github.com/is7qin/c3api/internal/handler/org"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"

	// Registers pgtest's repository-dependent hooks (模板库 = 迁移后的完整 schema)。
	_ "github.com/is7qin/c3api/internal/testsupport/pgtest/pgrepo"
)

// routeEmailCodeStore 服务构造的必选依赖（本用例不碰验证码）。
type routeEmailCodeStore struct{}

func (routeEmailCodeStore) GetEmailCode(context.Context, string, string) (*domain.EmailCode, error) {
	return nil, nil
}

func (routeEmailCodeStore) UpsertEmailCode(context.Context, string, string, string, time.Time) (*domain.EmailCode, error) {
	return nil, nil
}

func (routeEmailCodeStore) IncrementEmailCodeAttempts(context.Context, string, string) (int, error) {
	return 0, nil
}

func (routeEmailCodeStore) DeleteEmailCode(context.Context, string, string) error { return nil }

// routeSnapshotProvider 最小 auth.SnapshotProvider：JWT 分支只查用户快照
// （mk- 分支不参与本用例）。真实实现是 proxy.Auth，路由矩阵不依赖其内部。
type routeSnapshotProvider map[int64]domain.UserSnapshot

func (p routeSnapshotProvider) UserSnapshot(userID int64) (domain.UserSnapshot, bool) {
	sn, ok := p[userID]
	return sn, ok
}

func (routeSnapshotProvider) AuthenticateManagement(*http.Request) (domain.ManagementKeyMeta, bool) {
	return domain.ManagementKeyMeta{}, false
}

// routeMembershipProvider 把 auth.MembershipSnapshot 接到 OrgMembershipProvider
// （生产是 proxy.Auth 的同名方法；本用例只需要真实快照 + 薄适配，不引入 proxy）。
type routeMembershipProvider struct{ snap *auth.MembershipSnapshot }

func (p routeMembershipProvider) OrgMembership(userID int64) (auth.OrgMembership, bool) {
	return p.snap.MembershipOf(userID)
}

// routeOrgFundReloader 资金域重载 kick 的空实现（生产是 *billing.Balances）：
// 转账服务的 fail-closed 判据是「资金域是否装配」，装配一个 no-op 即代表性装配。
type routeOrgFundReloader struct{}

func (routeOrgFundReloader) RequestOrgFundReload() {}

// orgRouteFixture 一份生产形态装配：真库 + 真 service + 真 org/user 生成包
// router + 真 server.NewServer。
type orgRouteFixture struct {
	srv        *Server
	svc        *service.Service
	repos      *repository.Repository
	iss        *auth.Issuer
	orgHandler http.Handler
	orgID      int64
	ownerID    int64
	memberID   int64
	outsiderID int64
	ownerTok   string
	memberTok  string
	outsiderTk string
}

// newOrgRouteFixture 建库/用户/组织（owner + member 两个 active 成员，外加一个
// 非成员 outsider）并把 membership 快照灌进 auth.MembershipSnapshot（组织面
// 中间件的真实读面）。
func newOrgRouteFixture(t *testing.T) *orgRouteFixture {
	t.Helper()
	ctx := context.Background()
	dsn := pgtest.Clone(t)
	pool := pgtest.OpenPool(t, dsn)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	repos, err := repository.NewWithPG(ctx, entsql.OpenDB(dialect.Postgres, db), false, pool)
	require.NoError(t, err)

	svc := service.New(service.Deps{
		Store:          repos,
		Invalidate:     service.NopInvalidator{},
		EmailCodeStore: routeEmailCodeStore{},
		OrgFundReload:  routeOrgFundReloader{},
	})

	newUser := func(email string) *domain.User {
		u, err := repos.CreateUser(ctx, &domain.User{
			Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
		})
		require.NoError(t, err)
		return u
	}
	owner := newUser("route-owner@example.com")
	member := newUser("route-member@example.com")
	outsider := newUser("route-outsider@example.com")

	org, err := svc.CreateOrganization(ctx, "route-matrix", owner.ID)
	require.NoError(t, err)
	_, err = svc.ReplaceOrgMembers(ctx, org.ID, owner.ID, []int64{owner.ID, member.ID})
	require.NoError(t, err)
	// 组织钱包有一笔流水 ⇒ ledger 的 200 分支断言「entries 非 null 且有序」而不是空表。
	_, _, err = svc.CreditOrgWallet(ctx, org.ID, 5000, nil, nil, owner.ID)
	require.NoError(t, err)

	// auth 面：用户快照（RequireIdentity 的 status/token_version 判据）+ 独立
	// membership 快照（RequireOrgOwner 的真实读面，K9）。
	iss := auth.NewIssuer("org-route-matrix-secret")
	prov := routeSnapshotProvider{
		owner.ID:    {Status: domain.UserStatusActive, Role: domain.RoleUser},
		member.ID:   {Status: domain.UserStatusActive, Role: domain.RoleUser},
		outsider.ID: {Status: domain.UserStatusActive, Role: domain.RoleUser},
	}
	memberships := auth.NewMembershipSnapshot()
	facts, err := repos.LoadOrgMemberships(ctx)
	require.NoError(t, err)
	memberships.Store(facts)
	_, ownerIsMember := memberships.MembershipOf(owner.ID)
	require.True(t, ownerIsMember, "membership 快照必须含 active owner 事实（RequireOrgOwner 的真实读面）")

	tok := func(userID int64, email string) string {
		s, err := iss.Issue(userID, email, string(domain.RoleUser), 0)
		require.NoError(t, err)
		return s
	}

	orgHandler := orgapi.Router(svc, iss, prov, routeMembershipProvider{snap: memberships})
	srv := NewServer(Options{
		JWTIssuer:   iss,
		Auth:        prov,
		MaxInflight: 1024,
		OrgHandler:  orgHandler,
		UserHandler: userapi.Router(svc, iss, prov, nil, nil, userapi.Features{}),
	})
	return &orgRouteFixture{
		srv: srv, svc: svc, repos: repos, iss: iss, orgHandler: orgHandler,
		orgID: org.ID, ownerID: owner.ID, memberID: member.ID, outsiderID: outsider.ID,
		ownerTok: tok(owner.ID, owner.Email), memberTok: tok(member.ID, member.Email),
		outsiderTk: tok(outsider.ID, outsider.Email),
	}
}

// do 发一条请求（urlPath 必须是**请求行里的真实路径**：本用例的目的就是走
// server 的 chi 路由树，绝不能绕过 ServeHTTP 直调 handler）。
func (f *orgRouteFixture) do(t *testing.T, method, urlPath, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rdr = bytes.NewReader(raw)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, urlPath, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

// jsonObject 解出顶层对象（键集断言用；非对象直接失败）。
func jsonObject(t *testing.T, rec *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &obj), "响应必须是 JSON 对象：%s", rec.Body.String())
	return obj
}

func keys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestOrgOwnerSurfaceRouteMatrix 真 server.NewServer 的挂载级矩阵（F1/F8/F10）。
func TestOrgOwnerSurfaceRouteMatrix(t *testing.T) {
	f := newOrgRouteFixture(t)

	// —— owner：五条路径各自 200 ——
	t.Run("owner 200", func(t *testing.T) {
		// GET /api/user/org（P1 主读端点；只挂通配 pattern 时这条落 user handler 404）
		rec := f.do(t, http.MethodGet, "/api/user/org", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org 必须 200：%s", rec.Body.String())
		summary := jsonObject(t, rec)
		require.ElementsMatch(t, []string{"organization", "wallet", "member_count", "pending_invites"}, keys(summary))
		var mc int64
		require.NoError(t, json.Unmarshal(summary["member_count"], &mc))
		require.Equal(t, int64(2), mc)
		var org struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		require.NoError(t, json.Unmarshal(summary["organization"], &org))
		require.Equal(t, f.orgID, org.ID)

		// PATCH /api/user/org（第二条只挂通配时不可达的冻结端点）
		rec = f.do(t, http.MethodPatch, "/api/user/org", f.ownerTok, map[string]any{"name": "route-renamed"})
		require.Equal(t, http.StatusOK, rec.Code, "PATCH /api/user/org 必须 200：%s", rec.Body.String())
		var patched struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patched))
		require.Equal(t, f.orgID, patched.ID)
		require.Equal(t, "route-renamed", patched.Name)

		// GET /api/user/org/members
		rec = f.do(t, http.MethodGet, "/api/user/org/members", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/members 必须 200：%s", rec.Body.String())
		roster := jsonObject(t, rec)
		var members []json.RawMessage
		require.NoError(t, json.Unmarshal(roster["members"], &members))
		require.Len(t, members, 2, "roster 只列 active 成员（owner + member）")

		// GET /api/user/org/ledger（F8：路由可达 + 分页结构 = entries 数组）
		rec = f.do(t, http.MethodGet, "/api/user/org/ledger?limit=10", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/ledger 必须 200：%s", rec.Body.String())
		ledger := jsonObject(t, rec)
		require.ElementsMatch(t, []string{"entries"}, keys(ledger), "ledger 回执结构 = {entries:[...]}")
		var entries []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(ledger["entries"], &entries), "entries 必须是数组（不是 null）")
		require.NotEmpty(t, entries, "前面已写一笔 admin_credit，ledger 必须至少一行")
		require.ElementsMatch(t, []string{
			"id", "kind", "amount", "balance_after", "receivables_after",
			"covered", "last_usage_id", "request_key", "actor_id", "memo", "created_at",
		}, keys(entries[0]), "ledger 行键集是契约")

		// GET /api/user/me/org（user handler；F10 键集恰 5 个）
		rec = f.do(t, http.MethodGet, "/api/user/me/org", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/me/org 必须 200：%s", rec.Body.String())
		me := jsonObject(t, rec)
		require.ElementsMatch(t, []string{
			"role", "use_org_balance", "fallback_personal", "spend_limit_millis", "spend_used_millis",
		}, keys(me), "K10 字段白名单：出现 org_id / 组织余额 / 应收 / 其它成员任一键即红（F10）")
	})

	// —— 非 owner：org 面所有路径 404（不 403，避免存在性 Oracle）——
	t.Run("non-owner 404", func(t *testing.T) {
		orgPaths := []struct{ method, path string }{
			{http.MethodGet, "/api/user/org"},
			{http.MethodPatch, "/api/user/org"},
			{http.MethodGet, "/api/user/org/members"},
			{http.MethodGet, "/api/user/org/ledger"},
		}
		for _, p := range orgPaths {
			var rec *httptest.ResponseRecorder
			if p.method == http.MethodPatch {
				rec = f.do(t, p.method, p.path, f.memberTok, map[string]any{"name": "member-cannot-rename"})
			} else {
				rec = f.do(t, p.method, p.path, f.memberTok, nil)
			}
			require.Equal(t, http.StatusNotFound, rec.Code, "%s %s：同组织 member 必须 404", p.method, p.path)
		}
		// 本人面：非成员 ⇒ 404（「没有自己的行」与「不存在」同构）。
		rec := f.do(t, http.MethodGet, "/api/user/me/org", f.outsiderTk, nil)
		require.Equal(t, http.StatusNotFound, rec.Code, "非成员 GET /api/user/me/org 必须 404")
	})

	// —— 未登录：五条路径全部 401（RequireIdentity 在授权之前）——
	t.Run("unauthenticated 401", func(t *testing.T) {
		for _, p := range []struct{ method, path string }{
			{http.MethodGet, "/api/user/org"},
			{http.MethodPatch, "/api/user/org"},
			{http.MethodGet, "/api/user/org/members"},
			{http.MethodGet, "/api/user/org/ledger"},
			{http.MethodGet, "/api/user/me/org"},
		} {
			rec := f.do(t, p.method, p.path, "", nil)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s：未登录必须 401", p.method, p.path)
		}
	})
}

// TestOrgTransferReceiptContractF6 转账回执的信息边界（裁决 P2-7 / 复验 F6）：
// 回执只含组织侧余额/应收 + 目标成员的**额度与用量**（roster 白名单同集合），
// 不得出现任何个人余额字段（尤其 out 的目标成员个人余额——owner 转 1 毫分即可
// 逐成员枚举他人钱包余额的那条披露面）。
func TestOrgTransferReceiptContractF6(t *testing.T) {
	f := newOrgRouteFixture(t)

	// owner 向 member 转出（组织已由 fixture 充入 5000 毫分）。
	body := map[string]any{
		"direction":      "out",
		"amount_millis":  120,
		"request_key":    "f6-out-1",
		"target_user_id": f.memberID,
	}
	rec := f.do(t, http.MethodPost, "/api/user/org/transfers", f.ownerTok, body)
	require.Equal(t, http.StatusOK, rec.Code, "POST /api/user/org/transfers：%s", rec.Body.String())

	// ① 顶层键集 = 契约（没有 user_balance_millis）。
	res := jsonObject(t, rec)
	require.ElementsMatch(t, []string{
		"direction", "amount_millis", "target_user_id", "org_wallet", "target", "duplicated",
	}, keys(res), "回执顶层键集是契约：出现任何 user_balance_millis/目标余额字段即红")
	require.NotContains(t, rec.Body.String(), "balance_millis",
		"回执不得出现任何 *balance_millis 字段（个人余额披露面）")

	// ② target 键集 = 额度与用量五字段（roster 白名单同集合），无个人余额。
	var target map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(res["target"], &target))
	require.ElementsMatch(t, []string{
		"user_id", "use_org_balance", "fallback_personal", "spend_limit_millis", "spend_used_millis",
	}, keys(target), "target 只含额度/用量事实（F6）")
	var targetUserID int64
	require.NoError(t, json.Unmarshal(target["user_id"], &targetUserID))
	require.Equal(t, f.memberID, targetUserID, "out 的 target = 收款成员")

	// ③ 组织侧余额/应收仍可见（owner 合法可见面）+ 幂等重放同形。
	var wallet map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(res["org_wallet"], &wallet))
	require.Contains(t, wallet, "balance", "组织余额由 org_wallet 承载")
	require.Contains(t, wallet, "receivables")

	rec = f.do(t, http.MethodPost, "/api/user/org/transfers", f.ownerTok, body)
	require.Equal(t, http.StatusOK, rec.Code)
	replay := jsonObject(t, rec)
	require.ElementsMatch(t, []string{
		"direction", "amount_millis", "target_user_id", "org_wallet", "target", "duplicated",
	}, keys(replay), "重放回执形状与首次一致")
	var duplicated bool
	require.NoError(t, json.Unmarshal(replay["duplicated"], &duplicated))
	require.True(t, duplicated, "同 request_key 重放必须 duplicated=true")
}
