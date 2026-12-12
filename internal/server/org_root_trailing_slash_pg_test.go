// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package server

// 组织组根尾斜杠形态（复验 P3-N3）：`/api/user/org/` 与 canonical `/api/user/org`
// **同 200**，不是 chi 兜底纯文本 404（修复前实测：该请求经 `/api/user/org/*` 通配
// 进入 org handler，但生成包的精确路由不认尾斜杠 ⇒ `404 page not found`），也不落到
// user handler。
//
// 选「同 200」而不是 301/307：仓里零重定向中间件（无 RedirectSlashes），给单个精确
// 路径引入新的重定向语义会改客户端可见行为，且 301 会让 PATCH 在部分客户端降级成
// GET/丢 body。归一后 GET/PATCH 与 canonical 完全同构。
//
// 只归一**组根**：子路径尾斜杠不是契约面（`/api/user/org/members/` 仍按 chi 默认
// 404），避免给整棵子树造隐式别名——本用例把两侧都钉住。

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOrgOwnerRootTrailingSlash 组根尾斜杠矩阵（真实 server.NewServer + 真库）。
func TestOrgOwnerRootTrailingSlash(t *testing.T) {
	f := newOrgRouteFixture(t)

	// ① GET：同 200 + 同一 JSON（同一 handler + 同一快照 ⇒ 逐字段相等）。
	canonical := f.do(t, http.MethodGet, "/api/user/org", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, canonical.Code)
	slashed := f.do(t, http.MethodGet, "/api/user/org/", f.ownerTok, nil)
	require.Equal(t, http.StatusOK, slashed.Code,
		"GET /api/user/org/ 必须与 canonical 同 200（归一后进 org handler）：%s", slashed.Body.String())
	require.Contains(t, slashed.Header().Get("Content-Type"), "application/json",
		"组根尾斜杠必须由 org 生成包返回 JSON 契约面（不是 chi 纯文本兜底）")
	require.JSONEq(t, canonical.Body.String(), slashed.Body.String(),
		"组根尾斜杠必须与 canonical 是同一个响应（修复前是 404 page not found）")

	// ② PATCH：尾斜杠不改变方法（301 会；同 200 不会）。
	rec := f.do(t, http.MethodPatch, "/api/user/org/", f.ownerTok, map[string]any{"name": "slash-renamed"})
	require.Equal(t, http.StatusOK, rec.Code, "PATCH /api/user/org/ 必须与 canonical 同 200：%s", rec.Body.String())
	var patched struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patched))
	require.Equal(t, f.orgID, patched.ID)
	require.Equal(t, "slash-renamed", patched.Name)

	// ③ 拒绝面仍走 org 链路（JSON 信封）：未登录 401、非 owner 404。这条同时证明请求
	//    没落进 user handler（user handler 的 /api/user/* 也会 401，但非 owner 的 404
	//    只有 org 中间件的 JSON 信封能给出；chi 兜底是纯文本）。
	rec = f.do(t, http.MethodGet, "/api/user/org/", "", nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "未登录 /api/user/org/ 必须 401")
	rec = f.do(t, http.MethodGet, "/api/user/org/", f.memberTok, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "非 owner /api/user/org/ 必须 404")
	requireJSONErrorEnvelope(t, rec,
		"非 owner 的组根尾斜杠 404 必须来自 org 中间件（JSON 信封），不是 chi 纯文本兜底")

	// ④ 子路径尾斜杠不是契约面：保持 chi 默认 404（本修复不给子树造隐式别名）。
	rec = f.do(t, http.MethodGet, "/api/user/org/members/", f.ownerTok, nil)
	require.Equal(t, http.StatusNotFound, rec.Code,
		"子路径尾斜杠不在本修复范围（无隐式别名）：%s", rec.Body.String())
}
