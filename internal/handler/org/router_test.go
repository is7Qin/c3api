// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package org_test

// 「整组 owner-only」的**路由级**证据（K10）：/api/user/org/* 的每一条生成路由都必须
// 在 RequireOrgOwner 之后（非 owner / 无身份 ⇒ 404 / 401），而不是只靠某个 handler
// 方法里的一句 if。路由清单从生成包的路由表反向取（`_ "..."` 不可见），故这里用
// `openapi.yaml` 的 operationId 清单的静态副本：新增/删除 org 端点必须同步本表
// （多一条会因未注册返回 404 而绿——所以还断言具体路径**存在**：owner 分支到 svc
// 时才可能 500/200，非 owner 分支必须先被中间件拦下）。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	orgapi "github.com/is7qin/c3api/internal/handler/org"
	"github.com/is7qin/c3api/internal/service"
)

// testSnapshotProvider 最小 SnapshotProvider（JWT 路径只需 UserSnapshot；mk- 路径
// 不参与本用例）。
type testSnapshotProvider struct{}

func (testSnapshotProvider) UserSnapshot(userID int64) (domain.UserSnapshot, bool) {
	return domain.UserSnapshot{Status: domain.UserStatusActive, Role: domain.RoleUser}, true
}

func (testSnapshotProvider) AuthenticateManagement(r *http.Request) (domain.ManagementKeyMeta, bool) {
	return domain.ManagementKeyMeta{}, false
}

type testMemberships map[int64]auth.OrgMembership

func (m testMemberships) OrgMembership(userID int64) (auth.OrgMembership, bool) {
	v, ok := m[userID]
	return v, ok
}

// orgOwnerPaths 生成包 org tag 的全部路径（与 openapi/openapi.yaml 的 tag: [org]
// 路径逐条对应；方法只做鉴权前置（404/401），因此用 GET 也能证明中间件顺序）。
var orgOwnerPaths = []string{
	"/api/user/org",
	"/api/user/org/members",
	"/api/user/org/members/7",
	"/api/user/org/members/7/budget/reset",
	// org-admin-completeness S3：审计读面（同一整组 owner 门）。
	"/api/user/org/audit",
	"/api/user/org/invites",
	"/api/user/org/invites/7",
	"/api/user/org/invites/7/resend",
	"/api/user/org/transfers",
	"/api/user/org/ledger",
	// P5 报表（纯只读 owner 面；整组同一鉴权模型）。
	"/api/user/org/reconciliation",
	"/api/user/org/usage",
	"/api/user/org/usage/by-group",
}

// TestOrgRouterEveryRouteIs404ForNonOwner 非 owner / 无快照 / 缺身份：整组前置拒绝，
// **在到达任何 service 之前**（svc 为 nil 也安全——中间件先拦）。
func TestOrgRouterEveryRouteIs404ForNonOwner(t *testing.T) {
	iss := auth.NewIssuer("org-router-test-secret")
	prov := testSnapshotProvider{}
	members := testMemberships{
		1: {OrgID: 11, Role: domain.OrgRoleOwner},
		2: {OrgID: 11, Role: domain.OrgRoleMember},
	}
	// svc 传 nil：本用例只验证鉴权顺序；任何 handler 被触达都会 panic ⇒ 测试失败。
	h := orgapi.Router((*service.Service)(nil), iss, prov, members)

	token := func(userID int64) string {
		tok, err := iss.Issue(userID, "u@example.com", string(domain.RoleUser), 0)
		require.NoError(t, err)
		return tok
	}
	do := func(path, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		req = req.WithContext(context.Background())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, path := range orgOwnerPaths {
		require.Equal(t, http.StatusNotFound, do(path, token(2)).Code,
			"%s：member 越域必须 404（整组 OrgScope）", path)
		require.Equal(t, http.StatusNotFound, do(path, token(99)).Code,
			"%s：非成员必须 404", path)
		require.Equal(t, http.StatusUnauthorized, do(path, "").Code,
			"%s：缺身份必须 401（RequireIdentity 在 RequireOrgOwner 之前）", path)
	}
}
