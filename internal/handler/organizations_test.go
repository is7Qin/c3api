// SPDX-License-Identifier: AGPL-3.0-or-later

package handler

// 管理面组织端点（/api/admin/organizations*）的 **HTTP 用例**（X13 / R2 F21）：
// 6 个端点各一条成功路径 + 404/409/400 代表各一条。语义矩阵在 service 层
// （fakestore_org_test.go）、错误收敛在 repository 的 PG 门禁——这里只钉
// 「路由 + 严格 decode + 状态码映射 + 契约字段搬运」。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
)

// newOrgAdminRouter 管理面路由（无中间件：鉴权在 server 层，本层只验 HTTP 语义）。
func newOrgAdminRouter(t *testing.T) (*fakeStore, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	store := newFakeStore()
	svc := service.New(service.Deps{
		Store: store, Invalidate: service.NopInvalidator{}, Auth: &fakeKeys{}, EmailCodeStore: store,
	})
	adminH := New(svc)
	r := chi.NewRouter()
	r.Mount("/", adminH.Router())
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	return store, do
}

// TestAdminOrganizationsHTTP 组织管理面 6 端点的 HTTP 契约（X13）。
func TestAdminOrganizationsHTTP(t *testing.T) {
	store, do := newOrgAdminRouter(t)
	// 成员替换会校验 user 引用存在性（缺失 → 400），需要真实 user 行。
	store.mu.Lock()
	store.users[1] = &domain.User{ID: 1, Email: "org-http-a@example.com", Status: domain.UserStatusActive}
	store.users[2] = &domain.User{ID: 2, Email: "org-http-b@example.com", Status: domain.UserStatusActive}
	store.mu.Unlock()

	// ① 列表：空表 → 200 `{items:[],total:0}`（org-admin-completeness S2：裸数组改信封）。
	rec := do(http.MethodGet, "/api/admin/organizations", "")
	require.Equal(t, http.StatusOK, rec.Code, "list: %s", rec.Body.String())
	var list OrganizationList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Empty(t, list.Items)
	require.Zero(t, list.Total)
	// 非法 status ⇒ 400（service 判；与 GET /users 的 role 宽松口径不同——管理台的
	// 状态筛选器静默忽略非法值会让管理员"以为筛了"）。
	rec = do(http.MethodGet, "/api/admin/organizations?status=nope", "")
	require.Equal(t, http.StatusBadRequest, rec.Code, "非法 status ⇒ 400: %s", rec.Body.String())
	// 合法 status / search / limit / offset 走通（筛选语义在 service/repository 的真库
	// 用例里；本层只验参数搬运不炸 + 契约形状）。
	for _, q := range []string{
		"?status=active", "?status=disabled", "?search=acme", "?search=a_b%25c",
		"?limit=10&offset=5", "?search=acme&status=active&limit=10&offset=0",
	} {
		rec = do(http.MethodGet, "/api/admin/organizations"+q, "")
		require.Equal(t, http.StatusOK, rec.Code, "list%s: %s", q, rec.Body.String())
		var page OrganizationList
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page), "list%s 必须是 {items,total} 信封：%s", q, rec.Body.String())
	}

	// 超长 search ⇒ 400（org-member-selfservice S3.5）：判据唯一在 service
	// （`orgSearchMaxRunes = 128` rune，`internal/service/org.go`），handler 只搬运；
	// oapi-codegen 运行期**不强制** `maxLength`（与 query enum 同款），所以这里必须钉住
	// 「超长既不是静默截断、也不是 200」。照 roster 的先例（`org_owner_pg_test.go` 的
	// `strings.Repeat("x", 129)`）。
	rec = do(http.MethodGet, "/api/admin/organizations?search="+strings.Repeat("x", 128), "")
	require.Equal(t, http.StatusOK, rec.Code, "128 rune 是上限内（含）：%s", rec.Body.String())
	rec = do(http.MethodGet, "/api/admin/organizations?search="+strings.Repeat("x", 129), "")
	require.Equal(t, http.StatusBadRequest, rec.Code, ">128 rune 的 search ⇒ 400（`ILIKE %q%` 无索引，越界拒而不是静默截断）: %s", rec.Body.String())
	// 反证：上限是 **rune** 不是 byte —— 64 个汉字 = 64 rune / 192 byte ⇒ 必须 200。
	rec = do(http.MethodGet, "/api/admin/organizations?search="+strings.Repeat("汉", 64), "")
	require.Equal(t, http.StatusOK, rec.Code, "上限按 rune 计（64 个汉字 = 192 byte 仍合法）: %s", rec.Body.String())
	rec = do(http.MethodGet, "/api/admin/organizations?search="+strings.Repeat("汉", 129), "")
	require.Equal(t, http.StatusBadRequest, rec.Code, "129 个汉字 ⇒ 400（rune 计数，不是 byte）: %s", rec.Body.String())

	// ② 创建：200 + 回显；空名 → 400。
	rec = do(http.MethodPost, "/api/admin/organizations", `{"name":"acme"}`)
	require.Equal(t, http.StatusOK, rec.Code, "create: %s", rec.Body.String())
	var org Organization
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &org))
	require.NotZero(t, org.ID)
	require.Equal(t, "acme", org.Name)
	require.Equal(t, OrganizationStatusActive, org.Status)
	rec = do(http.MethodPost, "/api/admin/organizations", `{"name":"   "}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "空名 ⇒ 400")

	// ③ 详情：200（成员/授予同帧）；缺失 id → 404。
	rec = do(http.MethodGet, fmt.Sprintf("/api/admin/organizations/%d", org.ID), "")
	require.Equal(t, http.StatusOK, rec.Code, "detail: %s", rec.Body.String())
	var detail OrganizationDetail
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Equal(t, org.ID, detail.Organization.ID)
	require.Empty(t, detail.Members)
	require.Empty(t, detail.GroupAssignments)
	rec = do(http.MethodGet, "/api/admin/organizations/999", "")
	require.Equal(t, http.StatusNotFound, rec.Code, "缺失组织 ⇒ 404")

	// ④ 改名/禁停：200；非法状态 → 400。
	rec = do(http.MethodPatch, fmt.Sprintf("/api/admin/organizations/%d", org.ID),
		`{"name":"acme-renamed","status":"disabled"}`)
	require.Equal(t, http.StatusOK, rec.Code, "patch: %s", rec.Body.String())
	var patched Organization
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patched))
	require.Equal(t, "acme-renamed", patched.Name)
	require.Equal(t, OrganizationStatusDisabled, patched.Status)
	rec = do(http.MethodPatch, fmt.Sprintf("/api/admin/organizations/%d", org.ID), `{"status":"nope"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "非法状态 ⇒ 400")

	// ⑤ 成员替换：200 + owner 角色；owner 不在列表 → 400；仓储冲突 → 409；
	// 组织不存在 → 404。
	rec = do(http.MethodPut, fmt.Sprintf("/api/admin/organizations/%d/members", org.ID),
		`{"owner_user_id":1,"user_ids":[2,1]}`)
	require.Equal(t, http.StatusOK, rec.Code, "put members: %s", rec.Body.String())
	var membersResp OrganizationMembersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &membersResp))
	require.Len(t, membersResp.Members, 2)
	for _, m := range membersResp.Members {
		if m.UserId == 1 {
			require.Equal(t, OrganizationMemberRole("owner"), m.Role)
		} else {
			require.Equal(t, OrganizationMemberRole("member"), m.Role)
		}
	}
	rec = do(http.MethodPut, fmt.Sprintf("/api/admin/organizations/%d/members", org.ID),
		`{"owner_user_id":1,"user_ids":[2]}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "owner 不在列表 ⇒ 400")
	store.mu.Lock()
	store.orgReplaceErr = fmt.Errorf("%w: user is already active in another organization", repository.ErrConflict)
	store.mu.Unlock()
	rec = do(http.MethodPut, fmt.Sprintf("/api/admin/organizations/%d/members", org.ID),
		`{"owner_user_id":1,"user_ids":[1,2]}`)
	require.Equal(t, http.StatusConflict, rec.Code, "仓储冲突（23505→ErrConflict）⇒ 409: %s", rec.Body.String())
	store.mu.Lock()
	store.orgReplaceErr = nil
	store.mu.Unlock()
	rec = do(http.MethodPut, "/api/admin/organizations/999/members", `{"owner_user_id":1,"user_ids":[1]}`)
	require.Equal(t, http.StatusNotFound, rec.Code, "组织不存在 ⇒ 404")

	// ⑥ 组织级分组授予替换：200（正常值→万分数→正常值往返）；非法组 → 400；
	// 组织不存在 → 404。
	rec = do(http.MethodPost, "/api/admin/groups", `{"name":"org-http-g","price_multiplier":1.5}`)
	require.Equal(t, http.StatusOK, rec.Code, "create group: %s", rec.Body.String())
	var g Group
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &g))
	rec = do(http.MethodPut, fmt.Sprintf("/api/admin/organizations/%d/group-assignments", org.ID),
		fmt.Sprintf(`{"group_assignments":[{"group_id":%d,"price_multiplier":0.5}]}`, *g.ID))
	require.Equal(t, http.StatusOK, rec.Code, "put assignments: %s", rec.Body.String())
	var assignsResp OrganizationGroupAssignmentsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &assignsResp))
	require.Len(t, assignsResp.GroupAssignments, 1)
	require.Equal(t, *g.ID, assignsResp.GroupAssignments[0].GroupId)
	require.NotNil(t, assignsResp.GroupAssignments[0].PriceMultiplier)
	require.Equal(t, 0.5, *assignsResp.GroupAssignments[0].PriceMultiplier, "正常值往返（万分数只在内部）")
	rec = do(http.MethodPut, fmt.Sprintf("/api/admin/organizations/%d/group-assignments", org.ID),
		`{"group_assignments":[{"group_id":999,"price_multiplier":1}]}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "不存在的组 ⇒ 400")
	rec = do(http.MethodPut, "/api/admin/organizations/999/group-assignments",
		`{"group_assignments":[]}`)
	require.Equal(t, http.StatusNotFound, rec.Code, "组织不存在 ⇒ 404")
}
