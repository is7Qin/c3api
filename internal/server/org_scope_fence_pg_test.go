// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package server

// §13-P4「scope-fence 站点清单 + 404 同构表」（裁决 P2-1，复验 F7）：把授权侧的
// 站点**枚举**出来，再用**真实 server 路由**逐站跑结论——不是手抄一份路径副本。
//
// # 清单的唯一事实源 = openapi.yaml
//
// `/api/user/org/*` 的站点集 = openapi 里 `tags: [org]` 的全部操作；`/api/user/me/*`
// 的站点集 = openapi 里 `tags: [user]` 且路径前缀 `/api/user/me/` 的操作。新增/删除
// 端点自动进出清单（零手抄漂移），同时与 org 生成包**实际注册的路由表**对拍
// （chi.Walk）：少注册一条即红——这正是「ledger 路由删掉全仓绿」那类假绿的机械门。
//
// # 每站的三条结论（真实 server.NewServer + 真实生成包 router + 真实 service）
//
//   - 非 owner（同组织 active member）⇒ **404 JSON 信封**（OrgScope 整组拒绝；不是
//     403，避免存在性 Oracle；也不是 chi 的纯文本 404/落 user handler 的 401）；
//   - 未登录 ⇒ **401**（`RequireIdentity` 在授权之前；契约见 auth/identity.go）；
//   - owner ⇒ 至少**进了 org handler**（JSON 响应而不是 chi 纯文本 404），证明该站
//     真的挂载在 org 前缀上而不是仅存在于 yaml。
//
// `/api/user/me/*` 未登录 ⇒ 401（本人面走既有 user tag，publicPaths 未放行）。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// openAPIMethods path item 里的 HTTP 方法键（其余键如 parameters/summary 是
// path 级字段，不是操作）。
var openAPIMethods = map[string]struct{}{
	"get": {}, "post": {}, "put": {}, "patch": {}, "delete": {},
	"head": {}, "options": {}, "trace": {},
}

// openAPIRoute 一条操作站点（method 大写 + 绝对路径模板）。
type openAPIRoute struct {
	method string
	path   string
}

// openAPIRoutesWithTag 解析 openapi.yaml，返回 tag 命中的全部操作（method 升序、
// path 升序），可选按路径前缀过滤。
func openAPIRoutesWithTag(t *testing.T, tag, pathPrefix string) []openAPIRoute {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "openapi", "openapi.yaml"))
	require.NoError(t, err, "读取 openapi 契约（scope-fence 站点清单的唯一事实源）")
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc), "解析 openapi.yaml")
	var out []openAPIRoute
	for path, item := range doc.Paths {
		if pathPrefix != "" && !strings.HasPrefix(path, pathPrefix) {
			continue
		}
		for key, node := range item {
			if _, ok := openAPIMethods[key]; !ok {
				continue
			}
			var op struct {
				Tags []string `yaml:"tags"`
			}
			if err := node.Decode(&op); err != nil {
				continue
			}
			for _, tg := range op.Tags {
				if tg == tag {
					out = append(out, openAPIRoute{method: strings.ToUpper(key), path: path})
					break
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].path != out[j].path {
			return out[i].path < out[j].path
		}
		return out[i].method < out[j].method
	})
	return out
}

// concretePath 把 openapi 路径模板里的参数替换成具体值（站点拒绝发生在路由匹配
// 之前/之后都与 id 无关；用固定值让请求可构造且可复现）。
func concretePath(p string) string {
	p = strings.ReplaceAll(p, "{userId}", "7")
	p = strings.ReplaceAll(p, "{id}", "7")
	return p
}

// walkRegisteredRoutes 收集一个 chi 路由上已注册的 "METHOD /pattern"（pattern 保留
// openapi 的参数名 form：chi 的 `{userId}` 与 yaml 一致）。
func walkRegisteredRoutes(t *testing.T, h http.Handler) []string {
	t.Helper()
	mux, ok := h.(chi.Routes)
	require.True(t, ok, "org 生成面必须是 chi 路由（HandlerWithOptions）")
	var out []string
	require.NoError(t, chi.Walk(mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		out = append(out, method+" "+route)
		return nil
	}))
	sort.Strings(out)
	return out
}

// TestOrgScopeFenceSiteListFullyRegistered 清单 ↔ 注册表双向闭合：
// spec §9.2 冻结的 13 条 owner 端点 + P5 的三条只读报表端点
// （`/api/user/org/reconciliation`、`/api/user/org/usage`、
// `/api/user/org/usage/by-group`）+ org-admin-completeness S3 的审计读面
// （`/api/user/org/audit`）= 17 条 tag=org 操作，
// 必须与 org 生成包**实际注册**的路由逐条相等。删除/新增任何一条（如复验变异 k：
// 删 ledger 路由）都会在这里红；新增 P5 报表端点而不同步本清单同样红（有意摩擦）。
func TestOrgScopeFenceSiteListFullyRegistered(t *testing.T) {
	f := newOrgRouteFixture(t)

	declared := openAPIRoutesWithTag(t, "org", "/api/user/org")
	require.Len(t, declared, 17,
		"spec §9.2 冻结 13 条 owner 端点 + P5 报表三条（reconciliation/usage/usage-by-group）+ S3 审计一条（audit）= 17 条；清单必须完整")
	want := make([]string, 0, len(declared))
	for _, r := range declared {
		want = append(want, r.method+" "+r.path)
	}
	sort.Strings(want)

	got := walkRegisteredRoutes(t, f.orgHandler)
	require.Equal(t, want, got, "org 生成包注册集必须 == openapi tag=org 清单（少注册/多注册都红）")
}

// TestOrgScopeFenceSitesThroughRealServer 逐站结论（真实 server.NewServer 路由）。
func TestOrgScopeFenceSitesThroughRealServer(t *testing.T) {
	f := newOrgRouteFixture(t)
	declared := openAPIRoutesWithTag(t, "org", "/api/user/org")
	require.NotEmpty(t, declared)

	for _, site := range declared {
		urlPath := concretePath(site.path)
		t.Run(site.method+" "+site.path, func(t *testing.T) {
			// ① 非 owner（同组织 active member）：404 JSON 信封。
			rec := f.do(t, site.method, urlPath, f.memberTok, nil)
			require.Equal(t, http.StatusNotFound, rec.Code,
				"非 owner 必须 404（越域不暴露存在性）：%s", rec.Body.String())
			requireJSONErrorEnvelope(t, rec, "非 owner 的 404 必须来自 org 中间件（JSON 信封），不是 chi/user handler 的纯文本 404")

			// ② 未登录：401（RequireIdentity 先于 RequireOrgOwner）。
			rec = f.do(t, site.method, urlPath, "", nil)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "未登录必须 401：%s", rec.Body.String())

			// ③ owner：必须真的进 org handler（JSON 响应；未挂载/未注册时是 chi 纯文本 404）。
			rec = f.do(t, site.method, urlPath, f.ownerTok, nil)
			require.NotEqual(t, "404 page not found\n", rec.Body.String(),
				"owner 请求落到 chi 兜底 ⇒ 该站点未挂在 server 的 org 前缀上")
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json",
				"owner 请求必须由 org 生成包 handler 处理（JSON 契约面）")
		})
	}
}

// TestMeScopeFenceUnauthenticatedIs401 `/api/user/me/*` 站点 × 未登录 ⇒ 401。
// 清单同样来自 openapi（tag user + 前缀 /api/user/me/），不手抄。
//
// 4 条 P4 本人面 + org-admin-completeness S1 的**自建组织**（`POST /api/user/me/org`）
// + S2 的**成员自退**（`POST /api/user/me/org/leave`）= **6** 条。落点门在
// `org_authz_boundary_test.go` 的 meRoot 前缀规则里（tag 必须恰为 user + 必须进 user
// 生成包）：误标成 org tag ⇒ 生成进 org 包 ⇒ 被整组 `RequireOrgOwner` 404，而对
// 「还没有组织」/「普通成员」的目标用户就是永久不可用。
func TestMeScopeFenceUnauthenticatedIs401(t *testing.T) {
	f := newOrgRouteFixture(t)
	declared := openAPIRoutesWithTag(t, "user", "/api/user/me/")
	require.Len(t, declared, 6,
		"spec §9.2 冻结 4 条 + S1 自建组织（POST /api/user/me/org）+ S2 成员自退（POST /api/user/me/org/leave）= 6 条 /api/user/me/* 端点")
	for _, site := range declared {
		rec := f.do(t, site.method, concretePath(site.path), "", nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code,
			"%s %s：未登录必须 401", site.method, site.path)
	}
}

// requireJSONErrorEnvelope 断言响应是 `{"error": ...}` JSON 信封（httpface.WriteErr）：
// 区分「org 中间件拒绝」与「chi 纯文本 404 / user handler 的 401」。
func requireJSONErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder, why string) {
	t.Helper()
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json", "%s：%s", why, rec.Body.String())
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "%s：响应必须是 JSON 对象", why)
	require.Contains(t, body, "error", "%s：拒绝面必须是 {\"error\": ...} 信封", why)
}
