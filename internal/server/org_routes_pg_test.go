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
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler"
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
	pool       *pgxpool.Pool
	iss        *auth.Issuer
	orgHandler http.Handler
	// prov 是**同一个** SnapshotProvider 映射（map 是引用类型）：用例可以在夹具
	// 建好之后追加用户（org-admin-completeness 的搜索/并发用例需要多人多组织）。
	prov       routeSnapshotProvider
	orgID      int64
	ownerID    int64
	memberID   int64
	outsiderID int64
	ownerTok   string
	memberTok  string
	outsiderTk string
	adminTok   string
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
		// P5 报表的 `days` 上限来自 Deps.Retention（= 配置 usage.stats_retention_days，
		// 与 retention worker 同源；K17）：路由矩阵里的 usage 端点要 200，必须有可依据
		// 的保留期；这里固定 30 且报表读聚合桶（不再依赖 usage_logs 保留期）。
		Retention: domain.Retention{Stats: 30},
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
	// membership 快照（RequireOrgOwner 的真实读面，K9）。另加一个**无 DB 行**的
	// 合成 platform_admin（admin 端点的 adminAuth 只读快照 role/status，不查库）：
	// 「owner 端点 ↔ admin 端点同数据对拍」需要真实管理面路由。
	const adminUserID = int64(990001)
	iss := auth.NewIssuer("org-route-matrix-secret")
	prov := routeSnapshotProvider{
		owner.ID:    {Status: domain.UserStatusActive, Role: domain.RoleUser},
		member.ID:   {Status: domain.UserStatusActive, Role: domain.RoleUser},
		outsider.ID: {Status: domain.UserStatusActive, Role: domain.RoleUser},
		adminUserID: {Status: domain.UserStatusActive, Role: domain.RolePlatformAdmin},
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
		// 管理面（真生成包 + 同一 svc）：owner 报表端点与 admin 报表端点的**同数据对拍**
		// 必须走两条真实路由 + 两种真实鉴权模型（同 service 内核 ⇒ 数据层同源）。
		AdminHandler: handler.New(svc).Router(),
		UserHandler:  userapi.Router(svc, iss, prov, nil, nil, userapi.Features{}),
	})
	return &orgRouteFixture{
		srv: srv, svc: svc, repos: repos, pool: pool, iss: iss, orgHandler: orgHandler, prov: prov,
		orgID: org.ID, ownerID: owner.ID, memberID: member.ID, outsiderID: outsider.ID,
		ownerTok: tok(owner.ID, owner.Email), memberTok: tok(member.ID, member.Email),
		outsiderTk: tok(outsider.ID, outsider.Email),
		adminTok:   tok(adminUserID, "route-admin@example.com"),
	}
}

// addUser 在夹具里追加一个真实用户行 + 鉴权快照 + JWT（用例内扩人用）。
//
// 快照必须与 DB 行一起加：`RequireIdentity` 的判据是**快照**（status/token_version），
// 只建 DB 行会让请求 401——那正是生产里 auth-sync 的职责。追加发生在任何并发请求
// 之前（用例顺序保证），因此不需要给 SnapshotProvider 加锁。
func (f *orgRouteFixture) addUser(t *testing.T, email string) (int64, string) {
	t.Helper()
	u, err := f.repos.CreateUser(context.Background(), &domain.User{
		Email: email, PasswordHash: "x", Role: domain.RoleUser, Status: domain.UserStatusActive,
	})
	require.NoError(t, err)
	f.prov[u.ID] = domain.UserSnapshot{Status: domain.UserStatusActive, Role: domain.RoleUser}
	tok, err := f.iss.Issue(u.ID, email, string(domain.RoleUser), 0)
	require.NoError(t, err)
	return u.ID, tok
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

		// GET /api/user/org/members（P5 S1/S2：O(成员) 分页 + total；行内无用量字段）
		rec = f.do(t, http.MethodGet, "/api/user/org/members", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/members 必须 200：%s", rec.Body.String())
		roster := jsonObject(t, rec)
		require.ElementsMatch(t, []string{"members", "total"}, keys(roster), "roster 回执 = {members:[...], total}")
		var members []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(roster["members"], &members))
		require.Len(t, members, 2, "roster 只列 active 成员（owner + member）")
		require.ElementsMatch(t, []string{
			"user_id", "email", "role", "use_org_balance", "fallback_personal",
			"spend_limit_millis", "spend_used_millis",
		}, keys(members[0]), "roster 行**只有额度计数器**：出现 usage_count/spent_millis 即红（P5 S1）")
		var rosterTotal int64
		require.NoError(t, json.Unmarshal(roster["total"], &rosterTotal))
		require.Equal(t, int64(2), rosterTotal)

		// 分页：limit=1 ⇒ 1 行 + total 仍 2；超上限 999 由服务端钳到 200。
		rec = f.do(t, http.MethodGet, "/api/user/org/members?limit=1&offset=0", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		page := jsonObject(t, rec)
		var pageMembers []json.RawMessage
		require.NoError(t, json.Unmarshal(page["members"], &pageMembers))
		require.Len(t, pageMembers, 1)
		require.NoError(t, json.Unmarshal(page["total"], &rosterTotal))
		require.Equal(t, int64(2), rosterTotal, "分页不改变 total")
		rec = f.do(t, http.MethodGet, "/api/user/org/members?limit=999", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "limit 超上限由服务端钳制（不是 400/%s）", rec.Body.String())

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

		// GET /api/user/org/reconciliation（P5：R4 恒等式；fixture 已充 5000 ⇒ ok=true）
		rec = f.do(t, http.MethodGet, "/api/user/org/reconciliation", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/reconciliation 必须 200：%s", rec.Body.String())
		recon := jsonObject(t, rec)
		require.ElementsMatch(t, []string{
			"credits", "debits", "write_offs", "balance", "receivables",
			"settled_cost_total", "expected", "delta", "ok",
		}, keys(recon), "对账回执键集是契约")
		var reconOK bool
		require.NoError(t, json.Unmarshal(recon["ok"], &reconOK))
		require.True(t, reconOK, "只充过一笔 admin_credit 且未结算 ⇒ 恒等式必须成立")
		var reconCredits, reconBalance, reconExpected int64
		require.NoError(t, json.Unmarshal(recon["credits"], &reconCredits))
		require.NoError(t, json.Unmarshal(recon["balance"], &reconBalance))
		require.NoError(t, json.Unmarshal(recon["expected"], &reconExpected))
		require.Equal(t, int64(5000), reconCredits)
		require.Equal(t, int64(5000), reconBalance)
		require.Equal(t, int64(0), reconExpected, "expected = I − O − W + R + WO = 5000 − 5000")

		// GET /api/user/org/usage?days=30（P5：聚合桶读面；fixture 无 org 用量行 ⇒ 空报表）
		rec = f.do(t, http.MethodGet, "/api/user/org/usage?days=30", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/usage 必须 200：%s", rec.Body.String())
		usage := jsonObject(t, rec)
		require.ElementsMatch(t, []string{
			"days", "from", "to", "model", "requests", "errors", "input_tokens", "output_tokens",
			"total_tokens", "cost", "daily", "models", "groups", "groups_total", "groups_truncated",
		}, keys(usage), "用量回执键集是契约")
		var usageDays int64
		require.NoError(t, json.Unmarshal(usage["days"], &usageDays))
		require.Equal(t, int64(30), usageDays, "days 原样回显")
		for _, arr := range []string{"daily", "models", "groups"} {
			var rows []json.RawMessage
			require.NoError(t, json.Unmarshal(usage[arr], &rows), "%s 必须是数组（不是 null）", arr)
			require.Empty(t, rows, "fixture 无 org 用量行 ⇒ %s 为空数组（K18：空数据按空数据渲染）", arr)
		}

		// GET /api/user/org/usage?days=31（超运行时上限 stats_retention_days=30）⇒ 400，
		// 且错误体回带 max_days（K17：前端据此收敛选择器，不静默裁剪）。
		rec = f.do(t, http.MethodGet, "/api/user/org/usage?days=31", f.ownerTok, nil)
		require.Equal(t, http.StatusBadRequest, rec.Code,
			"days 超 usage.stats_retention_days ⇒ 400（静默裁剪 = 把业务下降藏起来）：%s", rec.Body.String())
		var usageErr map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &usageErr))
		var errMaxDays int
		require.NoError(t, json.Unmarshal(usageErr["max_days"], &errMaxDays), "K17：400 必须携带 max_days")
		require.Equal(t, 30, errMaxDays, "max_days = 运行时 stats_retention_days")

		// GET /api/user/org/usage/by-group?days=30（合并前裁决 G1：owner 必须有分组×按天
		// 序列能力，形状与 admin by-group 完全同构；越域拒绝由整组 OrgScope 承担）。
		rec = f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=30", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/usage/by-group 必须 200：%s", rec.Body.String())
		byGroup := jsonObject(t, rec)
		require.ElementsMatch(t, []string{
			"days", "from", "to", "group_id", "requests", "errors", "input_tokens", "output_tokens",
			"total_tokens", "cost", "daily", "groups", "total_groups", "truncated",
		}, keys(byGroup), "owner by-group 回执键集是契约（与 admin 同一 schema）")
		for _, arr := range []string{"daily", "groups"} {
			var rows []json.RawMessage
			require.NoError(t, json.Unmarshal(byGroup[arr], &rows), "%s 必须是数组（不是 null）", arr)
			require.Empty(t, rows, "fixture 无 org×group 桶行 ⇒ %s 为空数组（K18：空数据按空数据渲染）", arr)
		}
		var byGroupTotal int64
		var byGroupTruncated bool
		require.NoError(t, json.Unmarshal(byGroup["total_groups"], &byGroupTotal))
		require.NoError(t, json.Unmarshal(byGroup["truncated"], &byGroupTruncated))
		require.Zero(t, byGroupTotal)
		require.False(t, byGroupTruncated, "无分组桶行 ⇒ truncated=false（有数据且 >100 才 true）")
		// group_id 模式：query 参数原样透传（负值由 service 判 400）。
		rec = f.do(t, http.MethodGet, "/api/user/org/usage/by-group?days=30&group_id=1", f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "owner by-group?group_id 必须 200：%s", rec.Body.String())
		var byGroupOne struct {
			GroupId int64 `json:"group_id"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &byGroupOne))
		require.Equal(t, int64(1), byGroupOne.GroupId, "group_id 必须原样回显")
		// 显式 group_id = 0 / 负数 ⇒ 400（与 openapi `minimum: 1` 一致；0 只是响应里的
		// 「未指定」哨兵，不是合法请求值——不靠「负值才拒」的模糊口径）。
		for _, invalidGroup := range []string{"0", "-1"} {
			rec = f.do(t, http.MethodGet,
				"/api/user/org/usage/by-group?days=30&group_id="+invalidGroup, f.ownerTok, nil)
			require.Equal(t, http.StatusBadRequest, rec.Code,
				"显式 group_id=%s 必须 400（openapi minimum: 1）：%s", invalidGroup, rec.Body.String())
		}
	})

	// —— 非 owner：org 面所有路径 404（不 403，避免存在性 Oracle）——
	t.Run("non-owner 404", func(t *testing.T) {
		orgPaths := []struct{ method, path string }{
			{http.MethodGet, "/api/user/org"},
			{http.MethodPatch, "/api/user/org"},
			{http.MethodGet, "/api/user/org/members"},
			{http.MethodGet, "/api/user/org/ledger"},
			{http.MethodGet, "/api/user/org/reconciliation"},
			{http.MethodGet, "/api/user/org/usage?days=30"},
			{http.MethodGet, "/api/user/org/usage/by-group?days=30"},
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

	// —— 未登录：全部路径 401（RequireIdentity 在授权之前）——
	t.Run("unauthenticated 401", func(t *testing.T) {
		for _, p := range []struct{ method, path string }{
			{http.MethodGet, "/api/user/org"},
			{http.MethodPatch, "/api/user/org"},
			{http.MethodGet, "/api/user/org/members"},
			{http.MethodGet, "/api/user/org/ledger"},
			{http.MethodGet, "/api/user/org/reconciliation"},
			{http.MethodGet, "/api/user/org/usage?days=30"},
			{http.MethodGet, "/api/user/org/usage/by-group?days=30"},
			{http.MethodGet, "/api/user/me/org"},
			// S1 邀请本人面（identity-only，落在 user tag 的 me 前缀下）。
			{http.MethodGet, "/api/user/me/invitations"},
			{http.MethodPost, "/api/user/me/invitations/accept"},
			{http.MethodPost, "/api/user/me/invitations/decline"},
			// S2 成员自退（identity-only，落在 user tag 的 me 前缀下）。
			{http.MethodPost, "/api/user/me/org/leave"},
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

// ---------------------------------------------------------------------------
// org-admin-completeness 的**路由级**证据（真 server.NewServer + 真库）
//   A1 用户自建组织（POST /api/user/me/org：handler → service → repo 四表原子）
//   A2 已有成员资格 ⇒ 409；并发双创建恰一成功
//   A3 未登录创建 ⇒ 401
//   A5 管理面组织搜索（组织名 / owner 邮箱 / 成员邮箱 + total + 分页 + 转义）
//   A8 owner 审计端点（本组织 / id 降序 / 越域 404）
// ---------------------------------------------------------------------------

// TestUserSelfCreateOrgA1A2A3 自建组织：落点（tag=user）与四表原子性、409、401。
//
// 为什么必须在 server 级：S1 的落点是**结构性**的（`/api/user/org/**` 整组
// RequireOrgOwner ⇒ 无成员资格 404，而目标用户恰好没有组织）。只有走
// `server.NewServer` 的真实挂载层才能证明这条 op 真的挂在 user 面前缀上。
func TestUserSelfCreateOrgA1A2A3(t *testing.T) {
	f := newOrgRouteFixture(t)
	ctx := context.Background()

	// —— A3：未登录 ⇒ 401（RequireIdentity 在一切业务之前）——
	rec := f.do(t, http.MethodPost, "/api/user/me/org", "", map[string]any{"name": "nope"})
	require.Equal(t, http.StatusUnauthorized, rec.Code, "未登录创建组织必须 401：%s", rec.Body.String())

	// —— A1：非成员（outsider）自建组织 ⇒ 200 + 成为 owner ——
	rec = f.do(t, http.MethodPost, "/api/user/me/org", f.outsiderTk, map[string]any{"name": "  self-made  "})
	require.Equal(t, http.StatusOK, rec.Code, "POST /api/user/me/org：%s", rec.Body.String())
	var created struct {
		ID        int64  `json:"ID"`
		Name      string `json:"Name"`
		Status    string `json:"Status"`
		CreatedBy int64  `json:"CreatedBy"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotZero(t, created.ID)
	require.Equal(t, "self-made", created.Name, "name 必须 trim（契约 maxLength 64 + 空名 400）")
	require.Equal(t, "active", created.Status)
	require.Equal(t, f.outsiderID, created.CreatedBy, "created_by = 创建者")

	// 四表原子性：组织 + 钱包（余额 0）+ owner 成员行（两开关 true/true）+ 审计。
	var (
		walletBalance int64
		role, status  string
		useBal, fallb bool
		auditAction   string
		auditActor    int64
	)
	require.NoError(t, f.pool.QueryRow(ctx,
		`SELECT balance FROM org_wallets WHERE org_id = $1`, created.ID).Scan(&walletBalance),
		"组织必须同时有钱包行（幽灵组织 = 结算侧 P3 拒绝付款）")
	require.Zero(t, walletBalance)
	require.NoError(t, f.pool.QueryRow(ctx,
		`SELECT role, status, use_org_balance, fallback_personal FROM org_members
		  WHERE org_id = $1 AND user_id = $2`, created.ID, f.outsiderID).
		Scan(&role, &status, &useBal, &fallb))
	require.Equal(t, "owner", role, "创建者必须是 owner")
	require.Equal(t, "active", status)
	require.True(t, useBal, "本单裁决：自建组织的 owner 默认 use_org_balance=true（列默认是 false）")
	require.True(t, fallb, "本单裁决：自建组织的 owner 默认 fallback_personal=true")
	require.NoError(t, f.pool.QueryRow(ctx,
		`SELECT action, actor_id FROM org_audit_log WHERE org_id = $1`, created.ID).
		Scan(&auditAction, &auditActor))
	require.Equal(t, string(domain.OrgAuditActionOrgCreate), auditAction, "必须落 org_create 审计行")
	require.Equal(t, f.outsiderID, auditActor)

	// 成员本人面立即可读（DB 直读；不依赖授权快照）⇒ 新 owner 的 /me 面看到 role=owner。
	rec = f.do(t, http.MethodGet, "/api/user/me/org", f.outsiderTk, nil)
	require.Equal(t, http.StatusOK, rec.Code, "创建后 GET /api/user/me/org：%s", rec.Body.String())
	var me struct {
		Role          string `json:"role"`
		UseOrgBalance bool   `json:"use_org_balance"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &me))
	require.Equal(t, "owner", me.Role)
	require.True(t, me.UseOrgBalance)

	// owner 面：授权快照重载后应能进入（invalidateOrgMembership 发的 Users 失效所
	// 保证的那件事；这里用一次真实装载代替等待 60s 的 auth-sync）。
	facts, err := f.repos.LoadOrgMemberships(ctx)
	require.NoError(t, err)
	loaded := false
	for _, fact := range facts {
		if fact.OrgID == created.ID && fact.Role == domain.OrgRoleOwner {
			loaded = true
		}
	}
	require.True(t, loaded, "新建组织的 owner 成员事实必须能被授权快照装载（K9 独立快照）")

	// —— A2 ①：同一用户再建 ⇒ 409（org_members_active_user 的 23505 映射）——
	rec = f.do(t, http.MethodPost, "/api/user/me/org", f.outsiderTk, map[string]any{"name": "second"})
	require.Equal(t, http.StatusConflict, rec.Code,
		"已有 active 成员资格 ⇒ 409（不是 500，也不是 400）：%s", rec.Body.String())

	// name 非法 ⇒ 400（trim 后空 / 超 64 字符）。
	for _, name := range []string{"   ", strings.Repeat("x", 65)} {
		rec = f.do(t, http.MethodPost, "/api/user/me/org", f.outsiderTk, map[string]any{"name": name})
		require.Equal(t, http.StatusBadRequest, rec.Code, "非法 name %q ⇒ 400：%s", name, rec.Body.String())
	}

	// —— A2 ②：并发双创建恰一成功 ——
	// 新用户（无组织）：两个请求同时打，**唯一判据是部分唯一索引**；应用层没有
	// 「先查再插」的检查可依赖。
	concurrentID, concurrentTok := f.addUser(t, "route-concurrent@example.com")
	require.NotZero(t, concurrentID)
	raw, err := json.Marshal(map[string]any{"name": "concurrent-org"})
	require.NoError(t, err)
	codes := make(chan int, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/user/me/org", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+concurrentTok)
			rec := httptest.NewRecorder()
			<-start // 屏障：两条请求同时起跑（不用 sleep 制造并发）
			f.srv.Handler().ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	var okCount, conflictCount int
	for code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("并发创建只允许 200/409，得到 %d", code)
		}
	}
	require.Equal(t, 1, okCount, "并发双创建恰一个成功")
	require.Equal(t, 1, conflictCount, "另一个必须是 409（索引判据）")
	// 该用户最终恰有一个组织（不变量：单组织）。
	var orgs int64
	require.NoError(t, f.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM org_members WHERE user_id = $1 AND status = 'active'`, concurrentID).Scan(&orgs))
	require.Equal(t, int64(1), orgs)
}

// TestAdminOrganizationSearchA5 管理面组织搜索（org-admin-completeness S2/A5）：
// 组织名 / owner 邮箱 / 成员邮箱三路命中 + total 与 items 同源 + 分页 + `%`/`_` 转义。
func TestAdminOrganizationSearchA5(t *testing.T) {
	f := newOrgRouteFixture(t)
	ctx := context.Background()

	// 造组织：每个用户只能在一个组织里 active ⇒ 每个组织用独立用户。
	mkOrg := func(name string, emails ...string) int64 {
		var ids []int64
		for _, e := range emails {
			id, _ := f.addUser(t, e)
			ids = append(ids, id)
		}
		org, err := f.svc.CreateOrganization(ctx, name, ids[0])
		require.NoError(t, err)
		_, err = f.svc.ReplaceOrgMembers(ctx, org.ID, ids[0], ids)
		require.NoError(t, err)
		return org.ID
	}
	acme := mkOrg("acme-corp", "acme_owner@example.com", "acme-member@example.com")
	// 两个「长得像」的组织/邮箱：`_` 与 `%` 若未转义就会假命中。
	underscore := mkOrg("ux1-org", "ux11@example.com")
	pct := mkOrg("100x-org", "100x@example.com")
	literalPct := mkOrg("100%-org", "100pct@example.com")

	list := func(query string) (ids []int64, total int64) {
		rec := f.do(t, http.MethodGet, "/api/admin/organizations"+query, f.adminTok, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/admin/organizations%s：%s", query, rec.Body.String())
		var page struct {
			Items []struct {
				ID int64 `json:"ID"`
			} `json:"items"`
			Total int64 `json:"total"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page), "响应必须是 {items,total} 信封：%s", rec.Body.String())
		for _, it := range page.Items {
			ids = append(ids, it.ID)
		}
		return ids, page.Total
	}

	// 基座：夹具组织（route-matrix）+ 上面 4 个 = 5。
	all, total := list("")
	require.Len(t, all, 5, "无筛选 ⇒ 全部组织")
	require.Equal(t, int64(5), total)

	// ① 组织名命中。
	got, total := list("?search=acme-corp")
	require.Equal(t, []int64{acme}, got)
	require.Equal(t, int64(1), total)

	// ② owner 邮箱命中（owner 也是成员行 ⇒ 同一条 EXISTS 覆盖）。
	got, total = list("?search=" + url.QueryEscape("acme_owner@example.com"))
	require.Equal(t, []int64{acme}, got)
	require.Equal(t, int64(1), total)

	// ③ 成员邮箱命中。
	got, total = list("?search=" + url.QueryEscape("acme-member"))
	require.Equal(t, []int64{acme}, got)
	require.Equal(t, int64(1), total)

	// ④ `_` 必须转义成字面量：搜 `ux1_org` 命中组织名 `ux1-org`? 不——`-`≠`_`。
	//    真正的判据：搜 `ux1_org`（字面 `_`）不得因通配符命中 ux1-org。
	got, total = list("?search=ux1_org")
	require.Empty(t, got, "`_` 未转义会变成单字符通配 ⇒ 假命中 ux1-org")
	require.Zero(t, total)

	// ⑤ `%` 同理：字面 `100%` 只命中名字里真有 % 的组织，不得命中 100x-org。
	got, total = list("?search=" + url.QueryEscape("100%"))
	require.Equal(t, []int64{literalPct}, got,
		"`%%` 未转义会变成「前面有 100 的一切」⇒ 假命中 100x-org（%d）", pct)
	require.Equal(t, int64(1), total)

	// ⑥ status 筛选（合法值走通；非法值 400 在 handler 用例里另有覆盖）。
	got, total = list("?status=active")
	require.Len(t, got, 5)
	require.Equal(t, int64(5), total)
	rec := f.do(t, http.MethodPatch, fmt.Sprintf("/api/admin/organizations/%d", underscore),
		f.adminTok, map[string]any{"status": "disabled"})
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	got, total = list("?status=disabled")
	require.Equal(t, []int64{underscore}, got)
	require.Equal(t, int64(1), total)
	got, total = list("?status=active")
	require.Len(t, got, 4)
	require.Equal(t, int64(4), total)

	// ⑦ 分页：total 与分页无关；id 升序。
	page1, total := list("?limit=2&offset=0")
	require.Len(t, page1, 2)
	require.Equal(t, int64(5), total)
	page2, total := list("?limit=2&offset=2")
	require.Len(t, page2, 2)
	require.Equal(t, int64(5), total)
	require.Less(t, page1[1], page2[0], "id 升序 + offset 不重叠")

	// ⑧ offset 越过末行：items 为空，但 total 必须仍是满足条件的总数（不是 0）。
	//    这是 total 走独立 COUNT 语句（而不是 COUNT(*) OVER () 单语句）的契约锚：
	//    窗口函数只存在于返回行上，空页会把 total 一起吞掉（P6 F4）。
	got, total = list("?limit=2&offset=50")
	require.Empty(t, got, "越界 offset 没有行")
	require.Equal(t, int64(5), total, "offset 越界不得让 total 归零（空页 ≠ 无数据）")
}

// TestOwnerAuditRouteA8 owner 审计端点（org-admin-completeness S3/A8）：本组织、
// id 降序、分页、越域 404（整组 OrgScope）。
func TestOwnerAuditRouteA8(t *testing.T) {
	f := newOrgRouteFixture(t)

	// 写三条审计：改名（org_patch）→ 成员资金面（member_funds）→ 额度重置（budget_reset）。
	rec := f.do(t, http.MethodPatch, "/api/user/org", f.ownerTok, map[string]any{"name": "audit-renamed"})
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	rec = f.do(t, http.MethodPatch, fmt.Sprintf("/api/user/org/members/%d", f.memberID),
		f.ownerTok, map[string]any{"use_org_balance": true})
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	rec = f.do(t, http.MethodPost, fmt.Sprintf("/api/user/org/members/%d/budget/reset", f.memberID),
		f.ownerTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())

	rec = f.do(t, http.MethodGet, "/api/user/org/audit", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/org/audit：%s", rec.Body.String())
	body := jsonObject(t, rec)
	require.ElementsMatch(t, []string{"entries"}, keys(body), "审计回执 = {entries:[...]}")
	var entries []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body["entries"], &entries), "entries 必须是数组（不是 null）")
	require.Len(t, entries, 3, "三次写命令各一行审计")
	require.ElementsMatch(t, []string{
		"id", "org_id", "actor_id", "action", "target_user_id", "prev_amount", "request_key", "created_at",
	}, keys(entries[0]), "字段 = 既有列（不新增审计表）")

	actions := make([]string, 0, len(entries))
	for _, e := range entries {
		var (
			action string
			orgID  int64
		)
		require.NoError(t, json.Unmarshal(e["action"], &action))
		require.NoError(t, json.Unmarshal(e["org_id"], &orgID))
		require.Equal(t, f.orgID, orgID, "只回本组织的行")
		actions = append(actions, action)
	}
	require.Equal(t, []string{"budget_reset", "member_funds", "org_patch"}, actions, "id 降序（最新在最前）")

	// 分页：limit=1&offset=1 ⇒ 第二新的一行。
	rec = f.do(t, http.MethodGet, "/api/user/org/audit?limit=1&offset=1", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var page struct {
		Entries []struct {
			Action string `json:"action"`
		} `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
	require.Len(t, page.Entries, 1)
	require.Equal(t, "member_funds", page.Entries[0].Action)

	// 越域：同组织 member ⇒ 404（整组 RequireOrgOwner）。
	rec = f.do(t, http.MethodGet, "/api/user/org/audit", f.memberTok, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "非 owner 读审计必须 404：%s", rec.Body.String())
	// 未登录 ⇒ 401。
	rec = f.do(t, http.MethodGet, "/api/user/org/audit", "", nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestOrgInviteOwnerPagingHTTP(t *testing.T) {
	f := newOrgRouteFixture(t)
	ctx := context.Background()
	other, err := f.svc.CreateOrganization(ctx, "other-org", f.outsiderID)
	require.NoError(t, err)
	// 另一组织的最新行既不能占本页位置，也不能计入 total。
	_, err = f.pool.Exec(ctx, `INSERT INTO org_invites
		(id, org_id, email_normalized, invited_by, status, token_hash, expires_at)
		SELECT n, CASE WHEN n = 206 THEN $1::bigint ELSE $2::bigint END,
		       n || '@example.com', $3,
		       (ARRAY['pending','accepted','declined','revoked','expired'])[1 + (n-1)%5],
		       'private-hash-' || n, '2026-08-31 00:00:00+00'
		FROM generate_series(1,206) n`, other.ID, f.orgID, f.ownerID)
	require.NoError(t, err)

	const path = "/api/user/org/invites"
	page := func(query string, count int) []orgapi.OrgInvite {
		t.Helper()
		rec := f.do(t, http.MethodGet, path+query, f.ownerTok, nil)
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), "token")
		require.NotContains(t, rec.Body.String(), "private-hash-")
		var body orgapi.OrgInviteList
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.NotNil(t, body.Invites)
		require.Equal(t, count, len(body.Invites), query)
		require.Equal(t, int64(205), body.Total)
		return body.Invites
	}
	last := page("?limit=20&offset=200", 5)
	for i, status := range []string{"expired", "revoked", "declined", "accepted", "pending"} {
		require.Equal(t, int64(5-i), last[i].Id)
		require.Equal(t, status, string(last[i].Status))
	}
	require.Equal(t, int64(205), page("", 200)[0].Id)
	require.Equal(t, int64(4), page("?limit=1&offset=201", 1)[0].Id)
	require.Equal(t, int64(6), page("?limit=999&offset=-5", 200)[199].Id)
	require.Equal(t, int64(204), page(fmt.Sprintf("?limit=1&offset=1&org_id=%d", other.ID), 1)[0].Id)
	page("?limit=20&offset=220", 0)
	require.Equal(t, http.StatusNotFound, f.do(t, http.MethodGet, path, f.memberTok, nil).Code)
	require.Equal(t, http.StatusUnauthorized, f.do(t, http.MethodGet, path, "", nil).Code)
}

// TestOrgLedgerOffsetPagingHTTP S3.1（org-member-selfservice）的**路由面**证据：
// `GET /api/user/org/ledger` 与 `/transfers` 的 `offset` 真分页（A5）。
//
// 为什么这条必须在 server 级：offset 要穿过 openapi 生成的 `*Params` → handler 搬运 →
// service 钳制 → repository SQL 四层，任何一层漏搬都会静默返回第 1 页（那种回归在纯
// service 用例里看不见）。
// 判据：
//   - 第 2 页与第 1 页 **id 不重叠**（排序键是唯一列 `id`）；
//   - 越过末页 ⇒ `entries: []`（**空数组不是 null、也不是错误**）；
//   - **本页不满 limit ⇒ 末页**（契约不带 total 的唯一末页信号）；
//   - transfers 是 ledger 的 kind 子集，同一 offset 语义。
func TestOrgLedgerOffsetPagingHTTP(t *testing.T) {
	f := newOrgRouteFixture(t)

	// 造 3 笔 transfer_out（组织余额 → 成员）：ledger 里因此多 3 行（fixture 已有 1 笔
	// admin_credit ⇒ ledger 共 4 行；transfers 只有这 3 行）。
	for i := 0; i < 3; i++ {
		rec := f.do(t, http.MethodPost, "/api/user/org/transfers", f.ownerTok, map[string]any{
			"direction": "out", "amount_millis": 10,
			"request_key": fmt.Sprintf("offset-page-%d", i), "target_user_id": f.memberID,
		})
		require.Equal(t, http.StatusOK, rec.Code, "第 %d 笔转账：%s", i, rec.Body.String())
	}

	entryIDs := func(t *testing.T, rec *httptest.ResponseRecorder) []int64 {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body struct {
			Entries []struct {
				ID int64 `json:"id"`
			} `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		out := make([]int64, 0, len(body.Entries))
		for _, e := range body.Entries {
			out = append(out, e.ID)
		}
		return out
	}

	// —— ledger：4 行，limit=2 ⇒ 页 1 = [4,3]、页 2 = [2,1] ——
	page1 := entryIDs(t, f.do(t, http.MethodGet, "/api/user/org/ledger?limit=2&offset=0", f.ownerTok, nil))
	page2 := entryIDs(t, f.do(t, http.MethodGet, "/api/user/org/ledger?limit=2&offset=2", f.ownerTok, nil))
	require.Len(t, page1, 2, "第 1 页满页")
	require.Len(t, page2, 2, "第 2 页满页")
	require.Greater(t, page1[1], page2[0], "id 降序跨页连续（不得重叠/跳行）")
	require.NotEqual(t, page1[0], page2[0], "第 2 页不得与第 1 页重叠")

	// 越过末页 ⇒ 空数组（不是错误、不是 null）。
	rec := f.do(t, http.MethodGet, "/api/user/org/ledger?limit=2&offset=99", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, "越过末页必须 200：%s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"entries":[]`, "越过末页 ⇒ 空数组（不是 null，也不是错误）")

	// —— transfers：3 行 ⇒ 页 1 = 2 行、页 2 = 1 行（**本页不满 limit = 末页**）——
	t1 := entryIDs(t, f.do(t, http.MethodGet, "/api/user/org/transfers?limit=2&offset=0", f.ownerTok, nil))
	t2 := entryIDs(t, f.do(t, http.MethodGet, "/api/user/org/transfers?limit=2&offset=2", f.ownerTok, nil))
	require.Len(t, t1, 2)
	require.Len(t, t2, 1, "3 笔转账、limit=2 ⇒ 第 2 页只剩 1 行（本页不满 = 末页）")
	require.Greater(t, t1[1], t2[0], "id 降序跨页连续")

	// 负数 offset：schema 声明 minimum=0，但服务端仍必须把它归零（不是 500）。
	neg := entryIDs(t, f.do(t, http.MethodGet, "/api/user/org/ledger?limit=2&offset=-3", f.ownerTok, nil))
	require.Equal(t, page1, neg, "offset<0 归零（与第 1 页同一结果）")
}

// TestUserMeInviteAndLeaveHTTP 用户面新接线的**路由面**证据（P6 评审 B-I1）：
// `GET /api/user/me/invitations`、`POST /api/user/me/invitations/{accept,decline}`、
// `POST /api/user/me/org/leave` 走 `server.NewServer` 的真实挂载层（user 生成包 +
// 真 service/仓库/PG）。
//
// 为什么必须在 server 级：这些 handler（`me_org.go` 的 `invitationAction` 指针
// 解引用、`OrgMemberRemovalStatus` 转换）此前**零覆盖**，与 `org_routes_pg_test.go`
// 对 leave 只断言 401 同病——handler 单元测试不经过 `server.NewServer` 的挂载/鉴权
// 分层，而「service 全绿、HTTP 恒 400/404」的断线只有真装配才看得见。
//
// 判据（A1–A3 的 HTTP 面）：
//  1. 列表含 `id`，且只回 pending（declined / accepted 的行不出现）；
//  2. `{"id":N}` accept ⇒ 200 并建立 membership（`GET /api/user/me/org` 200 member）；
//  3. `{"id":N,"token":"x"}` 同给与 `{}` 都缺 ⇒ 400（判据唯一在 service 的 locator）；
//  4. 已 accepted 再 accept ⇒ 409（与 `{token}` 同码，同一事务闭包）；
//  5. leave：member ⇒ 200（软删 status=removed）→ 本人面/重复 ⇒ 404；
//     owner ⇒ 409（不降级 404）；非成员 ⇒ 404。
func TestUserMeInviteAndLeaveHTTP(t *testing.T) {
	f := newOrgRouteFixture(t)
	_, inviteeTok := f.addUser(t, "route-invitee@example.com")

	// requireEmptyInvitations：空态必须是 `"invitations":[]`（不是 null）。
	requireEmptyInvitations := func(bearer, msg string) {
		t.Helper()
		rec := f.do(t, http.MethodGet, "/api/user/me/invitations", bearer, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/me/invitations 必须 200：%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), `"invitations":[]`, "%s", msg)
	}
	// listInvitations：解出本人面列表行（键集断言用）。
	listInvitations := func(bearer string) []map[string]json.RawMessage {
		t.Helper()
		rec := f.do(t, http.MethodGet, "/api/user/me/invitations", bearer, nil)
		require.Equal(t, http.StatusOK, rec.Code, "GET /api/user/me/invitations 必须 200：%s", rec.Body.String())
		body := jsonObject(t, rec)
		require.ElementsMatch(t, []string{"invitations"}, keys(body), "列表回执键集 = {invitations}")
		var rows []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(body["invitations"], &rows), "invitations 必须是数组：%s", rec.Body.String())
		return rows
	}
	inviteRowKeys := []string{"id", "org_name", "status", "expires_at", "created_at"}
	rowID := func(row map[string]json.RawMessage) int64 {
		t.Helper()
		var id int64
		require.NoError(t, json.Unmarshal(row["id"], &id), "列表行必须含 id（会话面定位键）")
		return id
	}
	// createInvite 经真实 owner 面创建邀请（email 折叠存储）；返回邀请 id——它就是本人面
	// accept/decline 的定位键。
	createInvite := func(email string) int64 {
		t.Helper()
		rec := f.do(t, http.MethodPost, "/api/user/org/invites", f.ownerTok, map[string]any{"email": email})
		require.Equal(t, http.StatusOK, rec.Code, "POST /api/user/org/invites：%s", rec.Body.String())
		var out struct {
			Invite struct {
				Id     int64  `json:"id"`
				Email  string `json:"email"`
				Status string `json:"status"`
			} `json:"invite"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		require.Greater(t, out.Invite.Id, int64(0), "邀请必须有 id（否则本人面提示条无法操作）")
		require.Equal(t, "pending", out.Invite.Status)
		require.Equal(t, email, out.Invite.Email, "邀请按折叠后的邮箱落库")
		return out.Invite.Id
	}

	// ① 空态基线：无邀请 ⇒ `invitations: []`。
	requireEmptyInvitations(inviteeTok, "无邀请 ⇒ 空数组（不是 null）")

	// ② 邀请 1：owner 建邀请；invitee 本人面列表按登录邮箱匹配拿到它（含 id）。
	invite1 := createInvite("route-invitee@example.com")
	rows := listInvitations(inviteeTok)
	require.Len(t, rows, 1, "只回发给登录邮箱的 pending 邀请")
	require.ElementsMatch(t, inviteRowKeys, keys(rows[0]), "本人面列表行键集 = 契约")
	require.Equal(t, invite1, rowID(rows[0]), "列表必须回 id（提示条一键操作的定位键）")
	require.JSONEq(t, `"pending"`, string(rows[0]["status"]))
	require.JSONEq(t, `"route-matrix"`, string(rows[0]["org_name"]))
	requireEmptyInvitations(f.outsiderTk, "收件人按登录邮箱匹配：outsider 看不到别人的邀请")

	// ③ decline `{id}` ⇒ 200；declined 行不再出现在 pending 列表里（只回 pending）。
	rec := f.do(t, http.MethodPost, "/api/user/me/invitations/decline", inviteeTok, map[string]any{"id": invite1})
	require.Equal(t, http.StatusOK, rec.Code, "POST decline {id} 必须 200：%s", rec.Body.String())
	declined := jsonObject(t, rec)
	require.ElementsMatch(t, []string{"org_name"}, keys(declined), "decline 回执 = {org_name}")
	require.JSONEq(t, `"route-matrix"`, string(declined["org_name"]))
	requireEmptyInvitations(inviteeTok, "declined 的邀请不得再出现在本人面列表（只回 pending）")

	// ④ 邀请 2：declined 不占 pending 唯一槽 ⇒ 新行、新 id；列表仍只回这一条 pending。
	invite2 := createInvite("route-invitee@example.com")
	require.NotEqual(t, invite1, invite2, "decline 后重新邀请必须落新行（id 定位不能指向旧终态行）")
	rows = listInvitations(inviteeTok)
	require.Len(t, rows, 1, "旧 declined 行不得混进 pending 列表")
	require.Equal(t, invite2, rowID(rows[0]))
	require.JSONEq(t, `"pending"`, string(rows[0]["status"]))

	// ⑤ 恰一（都给 / 都缺）⇒ 400；handler 只搬运，不重复判，且 400 不得建成员行。
	for _, body := range []map[string]any{
		{"id": invite2, "token": "x"},
		{},
	} {
		rec = f.do(t, http.MethodPost, "/api/user/me/invitations/accept", inviteeTok, body)
		require.Equal(t, http.StatusBadRequest, rec.Code, "accept %v 必须 400：%s", body, rec.Body.String())
	}
	rec = f.do(t, http.MethodGet, "/api/user/me/org", inviteeTok, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "400 不得建成员行（accept 前 GET me/org 必须 404）")

	// ⑥ `{id}` accept ⇒ 200 + 成员落库（`GET /api/user/me/org` 200 member）。
	rec = f.do(t, http.MethodPost, "/api/user/me/invitations/accept", inviteeTok, map[string]any{"id": invite2})
	require.Equal(t, http.StatusOK, rec.Code, "POST accept {id} 必须 200：%s", rec.Body.String())
	accepted := jsonObject(t, rec)
	require.ElementsMatch(t, []string{"org_name", "role"}, keys(accepted), "accept 回执 = {org_name, role}")
	require.JSONEq(t, `"route-matrix"`, string(accepted["org_name"]))
	require.JSONEq(t, `"member"`, string(accepted["role"]), "邀请恒为 member（org_invites 不存 role 列）")
	rec = f.do(t, http.MethodGet, "/api/user/me/org", inviteeTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, "accept 后必须建立 membership（GET me/org 200）：%s", rec.Body.String())
	me := jsonObject(t, rec)
	require.ElementsMatch(t, []string{
		"role", "use_org_balance", "fallback_personal", "spend_limit_millis", "spend_used_millis",
	}, keys(me), "K10 字段白名单不变")
	require.JSONEq(t, `"member"`, string(me["role"]))
	requireEmptyInvitations(inviteeTok, "accepted 的邀请不得再出现在本人面列表（只回 pending）")

	// ⑦ 重复 accept（已 accepted）⇒ 409（与 `{token}` 走同一闭包、同一条判定分支）。
	rec = f.do(t, http.MethodPost, "/api/user/me/invitations/accept", inviteeTok, map[string]any{"id": invite2})
	require.Equal(t, http.StatusConflict, rec.Code, "已 accepted 再按 id accept 必须 409：%s", rec.Body.String())

	// ⑧ leave：member ⇒ 200（软删 status=removed）→ 本人面 404 → 重复 404；
	//    owner ⇒ 409（不降级 404，且不改 owner 行）；非成员 ⇒ 404。
	rec = f.do(t, http.MethodPost, "/api/user/me/org/leave", f.memberTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, "member leave 必须 200：%s", rec.Body.String())
	left := jsonObject(t, rec)
	require.ElementsMatch(t, []string{"user_id", "status"}, keys(left), "leave 回执 = {user_id, status}")
	var leftUserID int64
	require.NoError(t, json.Unmarshal(left["user_id"], &leftUserID))
	require.Equal(t, f.memberID, leftUserID, "回执 user_id = 调用者本人")
	require.JSONEq(t, `"removed"`, string(left["status"]), "软删后行仍在（status=removed）")

	rec = f.do(t, http.MethodGet, "/api/user/me/org", f.memberTok, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "leave 后本人面必须 404（无 active 资格）")
	rec = f.do(t, http.MethodPost, "/api/user/me/org/leave", f.memberTok, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "重复 leave（已 removed）必须 404：%s", rec.Body.String())

	rec = f.do(t, http.MethodPost, "/api/user/me/org/leave", f.ownerTok, nil)
	require.Equal(t, http.StatusConflict, rec.Code, "owner leave 必须 409（U1）：%s", rec.Body.String())
	rec = f.do(t, http.MethodGet, "/api/user/me/org", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, rec.Code, "owner 的 409 不得改 owner 行：%s", rec.Body.String())

	rec = f.do(t, http.MethodPost, "/api/user/me/org/leave", f.outsiderTk, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "非成员 leave 必须 404：%s", rec.Body.String())
}
