// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/sserelay"
)

func TestHealthz(t *testing.T) {
	s := NewServer(Options{Logger: nil})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/healthz")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
	var body map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	require.Contains(t, body, "inflight")
	require.Contains(t, body, "goroutines")
	require.Contains(t, body, "heap")
	// /healthz 是进程/传输运行时探针（LB、编排器消费）：键集固定为这三项。
	// 业务层状态（如 proxy 的观测拒收计数）不得进入这里——它的家是
	// /api/admin/ops/workers（handler.StatsProvider）。本断言就是那道边界门。
	require.ElementsMatch(t, []string{"inflight", "goroutines", "heap"}, keysOf(body))
}

// keysOf 取 JSON 对象顶层键（边界断言用：多一个键就是越界）。
func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestUnknownPath404(t *testing.T) {
	s := NewServer(Options{})
	req := httptest.NewRequest(http.MethodGet, "/nope", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, 404, rec.Code)
}

// 规格：/api/admin/* 需要 platform_admin 身份；无/错凭证 → 401。
func TestAdminAuthRequired(t *testing.T) {
	iss := auth.NewIssuer("secret")
	tok, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})
	s := NewServer(Options{JWTIssuer: iss, Auth: fakeSnapshot{fakeUserStatus{roles: map[int64]domain.Role{1: domain.RolePlatformAdmin}}, fakeMgmt{}}, AdminHandler: admin})

	for _, tc := range []struct {
		name, auth string
		want       int
	}{
		{"no token", "", 401},
		{"wrong token", "Bearer nope", 401},
		{"non-bearer", "tok", 401},
		{"platform_admin JWT", "Bearer " + tok, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code)
		})
	}
}

// 回归：生产 main.go 同时设置 AdminHandler + AIHandler（各自 Mount("/") 曾
// 触发 chi 重复 Mount panic）。断言 /api/admin/* 与 /v1/* 分别打到对应 handler。
func TestAdminAndAIHandlersCoexist(t *testing.T) {
	iss := auth.NewIssuer("secret")
	tok, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpface.WriteJSON(w, http.StatusOK, map[string]any{"handler": "admin", "path": r.URL.Path})
	})
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpface.WriteJSON(w, http.StatusOK, map[string]any{"handler": "ai", "path": r.URL.Path})
	})
	s := NewServer(Options{JWTIssuer: iss, Auth: fakeSnapshot{fakeUserStatus{roles: map[int64]domain.Role{1: domain.RolePlatformAdmin}}, fakeMgmt{}}, MaxInflight: 1024, AdminHandler: admin, AIHandler: ai})

	for _, tc := range []struct {
		path, auth, wantHandler string
	}{
		{"/api/admin/templates", "Bearer " + tok, "admin"},
		{"/api/admin/templates/1", "Bearer " + tok, "admin"},
		{"/v1/chat/completions", "", "ai"},
		{"/v1/images/generations", "", "ai"},
		{"/v1/images/edits", "", "ai"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, "path %s: %s", tc.path, rec.Body.String())
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, tc.wantHandler, body["handler"], "path %s", tc.path)
		require.Equal(t, tc.path, body["path"], "path must be forwarded unchanged")
	}
}

// 回归：/favicon.svg 必须返回真实 SVG（index.html 引用 dist 根 favicon），
// 不能落入 SPA fallback 返回 text/html —— 浏览器会拒绝渲染错误 MIME 的 favicon。
func TestFaviconServedFromWebFS(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte(`<link rel="icon" href="/favicon.svg" />`)},
		"favicon.svg":   &fstest.MapFile{Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)},
		"assets/app.js": &fstest.MapFile{Data: []byte(`console.log("x")`)},
	}
	s := NewServer(Options{WebFS: fsys})

	req := httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code)
	require.Equal(t, "image/svg+xml", rec.Header().Get("Content-Type"))
	require.Contains(t, rec.Body.String(), "<svg")
	require.NotContains(t, rec.Body.String(), "<link") // 不能是 index.html

	// 对照组：SPA fallback 路径仍回 index.html（仅浏览器导航 Accept: text/html 触发）。
	req = httptest.NewRequest(http.MethodGet, "/groups", nil)
	req.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code)
	require.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"))
}

// 收尾（评审项）：/assets/* 不得渲染 HTML 目录列表——目录请求 404、文件
// 200（go:embed all:dist 裸 FileServerFS 会把目录枚举成 HTML 列表，静态资源
// 被遍历暴露）。
func TestAssetsNoDirectoryListing(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte(`<html></html>`)},
		"assets":        &fstest.MapFile{Mode: fs.ModeDir},
		"assets/app.js": &fstest.MapFile{Data: []byte(`console.log(1)`)},
	}
	s := NewServer(Options{WebFS: fsys})

	req := httptest.NewRequest(http.MethodGet, "/assets/", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, "目录请求 404（不渲染目录列表）")

	req = httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "文件请求不受影响")
	require.Contains(t, rec.Body.String(), "console.log(1)")
}

// 回归（SPA 深链 404）：AI 面曾用 Mount("/", …) 注册 /* 通配，吞掉所有
// 未匹配路径——/app、/user 深链绕行 AI 组后落到子路由默认 404（根 SPA
// fallback 不可达），冷启动时更会被 planReadyGate 误判 503（控制台不可达）。
// AI 面实际只占 /v1/*（proxy.AIRouter），必须以静态前缀挂载。本用例显式同时
// 装配 AIHandler + WebFS——此前无此组合用例，是 漏网的原因。
func TestSPADeepLinksWithAIHandlerMounted(t *testing.T) {
	fsys := fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<html>app</html>`)},
	}
	// 门替身：AI 面一律 503（模拟计划未就绪）；SPA 页面绝不允许吃这个 503。
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	s := NewServer(Options{MaxInflight: 1024, AIHandler: ai, WebFS: fsys})

	for _, p := range []string{"/app", "/app/accounts", "/app/ops", "/user", "/user/login", "/user/keys"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "深链 %s 必须回 index.html（不得被 AI 通配吞掉/误吃门 503）", p)
		require.Equal(t, "text/html; charset=utf-8", rec.Header().Get("Content-Type"), "path %s", p)
		require.Contains(t, rec.Body.String(), "<html>app</html>", "path %s", p)
	}

	// AI 面仍进入 AIHandler（替身表现为 503）——挂载改动不得放行 AI 路径。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "/v1/* 必须仍进入 AIHandler")

	// 非浏览器导航（无 Accept: text/html）的未知路径 → 404，不回 index.html。
	req = httptest.NewRequest(http.MethodGet, "/app/accounts", nil)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)

	// 未知 API 路径 → 404（SPA fallback 不得吞 API 面）。
	req = httptest.NewRequest(http.MethodGet, "/api/nope", nil)
	req.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
}

// 规格 §10.6：全局在途上限，超限立即 429 + Retry-After: 1。
func TestInflightLimiterRejects(t *testing.T) {
	release := make(chan struct{})
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(200)
	})
	s := NewServer(Options{MaxInflight: 1, AIHandler: ai})

	firstDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		firstDone <- rec.Code
	}()
	for s.inflight.Load() < 1 { // 等首请求进入 limiter
		runtime.Gosched()
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "1", rec.Header().Get("Retry-After"))

	close(release)
	require.Equal(t, http.StatusOK, <-firstDone)
	require.Zero(t, s.inflight.Load())
}

// A4b（spec gemini-client-chat §4.2）：`/v1beta/*` 必须挂进 AI 面，且与 `/v1/*`
// 同属一个 inflightLimiter 组——未挂载则 gemini 客户端直接 404（路由不可达），
// 漏挂到组外则绕过在途上限（超限不 429，是真实过载风险）。
func TestGeminiV1BetaMountedUnderInflightLimiter(t *testing.T) {
	release := make(chan struct{})
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(200)
	})
	const geminiPath = "/v1beta/models/gemini-2.5-pro:generateContent"
	s := NewServer(Options{MaxInflight: 1, AIHandler: ai})

	firstDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, geminiPath, nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		firstDone <- rec.Code
	}()
	for s.inflight.Load() < 1 { // 等首请求进入 limiter
		runtime.Gosched()
	}

	// 第二个 gemini 请求命中同一个 limiter ⇒ 429 + Retry-After（不是 404、不是阻塞）。
	req := httptest.NewRequest(http.MethodPost, geminiPath, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code,
		"`/v1beta/*` 必须与 `/v1/*` 同组在途限流（404=未挂载，200=绕过限流）")
	require.Equal(t, "1", rec.Header().Get("Retry-After"))

	close(release)
	require.Equal(t, http.StatusOK, <-firstDone, "/v1beta 请求必须真的进入 AIHandler")
	require.Zero(t, s.inflight.Load())
}

// 契约回归（b881526）：server 包不再有 MaxInflight==0 → 50000 兜底——归一
// 唯一归 config.EffectiveMaxInflight（cmd/server 装配时传入 effective 值）。
// Options 零值 = AI 组全拒 429，测试 fixture 必须显式设值（见本文件其余用例）。
func TestZeroMaxInflightDeniesAllNoFallback(t *testing.T) {
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	s := NewServer(Options{AIHandler: ai})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "0 = deny-all（兜底已删，回归即 fallback 复活）")
	require.Zero(t, s.inflight.Load(), "拒绝路径不得泄漏计数")
}

// --- /admin 鉴权扩展（静态 token OR platform_admin JWT）+ /user 挂载 ---

// fakeUserStatus 测试替身（快照 provider，status+role 单次查找；roles 缺省 =
// RoleUser——与生产"快照角色"语义对齐：admin 测试必须显式授予）。
type fakeUserStatus struct {
	disabled      map[int64]bool
	roles         map[int64]domain.Role
	tokenVersions map[int64]int
}

func (f fakeUserStatus) UserSnapshot(userID int64) (domain.UserSnapshot, bool) {
	role := f.roles[userID]
	if role == "" {
		role = domain.RoleUser
	}
	tv := int64(f.tokenVersions[userID])
	if f.disabled[userID] {
		return domain.UserSnapshot{Status: domain.UserStatusDisabled, Role: role, TokenVersion: tv}, true
	}
	return domain.UserSnapshot{Status: domain.UserStatusActive, Role: role, TokenVersion: tv}, true
}

// fakeSnapshot 合并鉴权快照 provider（users + mgmt，spec 2026-10-09 §4.3）：adminAuth
// 两条分支同一 provider（同一 auth 只传一次）。嵌入两个 fake 即同时满足两接口。
type fakeSnapshot struct {
	fakeUserStatus
	fakeMgmt
}

// emptySnapshotProvider 快照缺失 provider（fail-closed 用例：启动首刷失败 /
// Reload 失败保留旧快照 / NOTIFY 丢失的模拟）。合并 provider：mgmt 恒 false。
type emptySnapshotProvider struct{}

func (emptySnapshotProvider) UserSnapshot(int64) (domain.UserSnapshot, bool) {
	return domain.UserSnapshot{}, false
}

func (emptySnapshotProvider) AuthenticateManagement(*http.Request) (domain.ManagementKeyMeta, bool) {
	return domain.ManagementKeyMeta{}, false
}

// 规格 /admin = platform_admin JWT 或 platform_admin 身份的管理 key（两个都过才拒）。
func TestAdminAuthTokenOrPlatformJWT(t *testing.T) {
	iss := auth.NewIssuer("secret")
	adminTok, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	userTok, err := iss.Issue(2, "user@example.com", string(domain.RoleUser), 0)
	require.NoError(t, err)
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	s := NewServer(Options{
		JWTIssuer: iss,
		// 快照 role 覆盖 claims.Role：user 1 = platform_admin（JWT 与快照一致
		// 才放行）；user 2 快照角色 = user → 即使 claims 伪造 platform_admin
		// 也 401（降权即时生效语义）。
		Auth: fakeSnapshot{
			fakeUserStatus{roles: map[int64]domain.Role{1: domain.RolePlatformAdmin, 3: domain.RolePlatformAdmin}},
			fakeMgmt{metas: map[string]domain.ManagementKeyMeta{
				"mk-admin": {ID: 10, UserID: 3, Status: domain.ManagementKeyStatusActive},
			}},
		},
		AdminHandler: admin,
	})

	for _, tc := range []struct {
		name, auth string
		want       int
	}{
		{"platform_admin JWT", "Bearer " + adminTok, 200},
		{"management key", "Bearer mk-admin", 200},
		{"user JWT", "Bearer " + userTok, 401},
		{"no token", "", 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code)
		})
	}
}

// 中间件注入（决策 5）：JWT 与管理 key 鉴权路径都把 owner UserID 写入 context
// （兑换码 created_by 用），且都注入资金操作者 FundsActor（user_id + token_version，
// 资金写命令用）。两分支逐字段断言。
func TestAdminUserIDContextInjection(t *testing.T) {
	iss := auth.NewIssuer("secret")
	tok, err := iss.Issue(7, "admin@example.com", string(domain.RolePlatformAdmin), 5)
	require.NoError(t, err)
	var gotID int64
	var gotOK bool
	var gotActor domain.FundsActor
	var gotActorOK bool
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID, gotOK = auth.UserIDFromContext(r.Context())
		gotActor, gotActorOK = domain.FundsActorFrom(r.Context())
		w.WriteHeader(200)
	})
	// JWT 分支：快照 TokenVersion 必须等于 claims.Ver（否则 401）；管理 key 分支：
	// 直接取 owner 快照的 TokenVersion。
	snaps := fakeUserStatus{
		roles:         map[int64]domain.Role{7: domain.RolePlatformAdmin, 9: domain.RolePlatformAdmin},
		tokenVersions: map[int64]int{7: 5, 9: 3},
	}
	mgmt := fakeMgmt{metas: map[string]domain.ManagementKeyMeta{
		"mk-owner": {ID: 20, UserID: 9, Status: domain.ManagementKeyStatusActive},
	}}

	for _, tc := range []struct {
		name, auth  string
		wantOK      bool
		wantID      int64
		wantActorTv int64
	}{
		{"platform_admin JWT 注入 UserID+FundsActor", "Bearer " + tok, true, 7, 5},
		{"管理 key 注入 owner UserID+FundsActor", "Bearer mk-owner", true, 9, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotID, gotOK, gotActor, gotActorOK = 0, false, domain.FundsActor{}, false
			s := NewServer(Options{JWTIssuer: iss, Auth: fakeSnapshot{snaps, mgmt}, AdminHandler: admin})
			req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
			req.Header.Set("Authorization", tc.auth)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			require.Equal(t, 200, rec.Code)
			require.Equal(t, tc.wantOK, gotOK, "context 注入标记")
			require.Equal(t, tc.wantID, gotID, "UserID 值")
			require.True(t, gotActorOK, "FundsActor 注入标记")
			require.Equal(t, tc.wantID, gotActor.UserID, "FundsActor.UserID")
			require.Equal(t, tc.wantActorTv, gotActor.TokenVersion, "FundsActor.TokenVersion")
		})
	}

	// UserStatus=nil（未装配提供者）→ JWT 路径整体拒绝（行为变化：旧实现
	// nil 放行——无快照角色可校验，fail-closed 语义一致；生产恒装配）。
	t.Run("UserStatus nil JWT 路径拒绝", func(t *testing.T) {
		gotID, gotOK, gotActor, gotActorOK = 0, false, domain.FundsActor{}, false
		s := NewServer(Options{JWTIssuer: iss, AdminHandler: admin})
		req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		require.Equal(t, 401, rec.Code, "nil 提供者 = 无快照角色 → 拒绝（fail-closed）")
		require.False(t, gotOK, "拒绝路径不注入 UserID")
		require.Zero(t, gotID)
		require.False(t, gotActorOK, "拒绝路径不注入 FundsActor")
	})
}

// 禁用 platform_admin 的 JWT → /admin 401（快照校验，不用 DB 直查）。
func TestAdminPlatformJWTPartialAdmin(t *testing.T) {
	iss := auth.NewIssuer("secret")
	tok, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	s := NewServer(Options{
		JWTIssuer: iss,
		// 快照角色 = platform_admin 但状态 disabled：快照 status 校验拒绝
		// （角色已过、状态不过——两条件独立校验）。
		Auth:         fakeSnapshot{fakeUserStatus{disabled: map[int64]bool{1: true}, roles: map[int64]domain.Role{1: domain.RolePlatformAdmin}}, fakeMgmt{}},
		AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }),
	})
	req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, 401, rec.Code, "禁用 platform_admin JWT 必须拒绝")
}

// 降权即时生效：旧 JWT（claims 仍 platform_admin）在快照刷新（模拟
// invalidate → Reload）后立即 401——快照 role 覆盖 claims.Role，无需等
// 24h TTL 过期。快照刷新 = 原地改 fake 共享 map（引用不变，中间件可见）。
func TestAdminRoleDowngradeImmediate(t *testing.T) {
	iss := auth.NewIssuer("secret")
	tok, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	roles := map[int64]domain.Role{1: domain.RolePlatformAdmin}
	admin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	s := NewServer(Options{
		JWTIssuer:    iss,
		Auth:         fakeSnapshot{fakeUserStatus{roles: roles}, fakeMgmt{}},
		AdminHandler: admin,
	})
	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, 200, do().Code, "降权前 platform_admin JWT 放行")

	roles[1] = domain.RoleUser // 快照刷新（Reload 换入新快照的等价物）
	require.Equal(t, 401, do().Code, "降权后旧 JWT 立即拒绝（无需等 TTL 过期）")
}

// 快照缺失 fail-closed：平台_admin JWT + 快照查无此人（启动首刷失败 /
// Reload 失败保留旧快照 / NOTIFY 丢失）→ 401，绝不放行。
func TestAdminSnapshotMissingFailClosed(t *testing.T) {
	iss := auth.NewIssuer("secret")
	tok, err := iss.Issue(1, "admin@example.com", string(domain.RolePlatformAdmin), 0)
	require.NoError(t, err)
	s := NewServer(Options{
		JWTIssuer:    iss,
		Auth:         emptySnapshotProvider{},
		AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }),
	})
	req := httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, 401, rec.Code, "快照缺失必须拒绝而非放行（fail-closed）")
}

// /user 挂载：注册公开可达；/user 其余路径经用户面路由器处理（401 无 JWT）。
func TestUserMount(t *testing.T) {
	userH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	s := NewServer(Options{UserHandler: userH})
	req := httptest.NewRequest(http.MethodGet, "/api/user/whatever", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, "/api/user/* 必须由 UserHandler 处理")
}

// --- 补压测修复回归（resp-ws 501 + statusWriter Hijack 语义） ---

// TestWSUpgradeThroughMiddlewareChain resp-ws 升级走完整中间件链必须成功
// （补压测发现：statusWriter 缺 http.Hijacker → accessLog 包裹后
// coder/websocket Accept 拿不到 Hijacker → 全部升级被 501 拒）。既有 proxy
// 单测直打 handler 绕过 server 中间件链，未暴露——此处必须过完整链
// （recoverer + accessLog + inflightLimiter）后升级并真实收发帧。
func TestWSUpgradeThroughMiddlewareChain(t *testing.T) {
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := aiclient.AcceptResponsesWS(w, r)
		if err != nil {
			return // Accept 已写出 4xx/501（回归点：此处不得走到）
		}
		defer conn.CloseNow()
		typ, msg, err := conn.Read(context.Background()) // 读一帧回一帧，证明连接真实可用
		if err != nil {
			return
		}
		_ = conn.Write(context.Background(), typ, msg)
	})
	s := NewServer(Options{MaxInflight: 1024, AIHandler: ai})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL+"/v1/responses", nil)
	require.NoError(t, err, "resp-ws 升级必须经完整中间件链成功（回归：statusWriter 缺 Hijacker → 501）")
	defer conn.CloseNow()
	require.NoError(t, conn.Write(context.Background(), websocket.MessageText, []byte("hi")))
	typ, msg, err := conn.Read(context.Background())
	require.NoError(t, err)
	require.Equal(t, websocket.MessageText, typ)
	require.Equal(t, "hi", string(msg))
}

// TestStatusWriterHijackSemantics statusWriter.Hijack 转发语义：Hijack 必须
// 直达底层 writer（接入真实 net/http server——hijack 后裸写 HTTP 响应，
// 客户端原样收到即证明转发成功）；底层不支持 Hijacker（httptest.Recorder）
// → 明确报错而非 panic。写头后的语义由底层自带（Go 1.26 写头后 Hijack 先
// flush 再接管——coder/websocket Accept 正是先 WriteHeader(101) 后 Hijack
// 的调用顺序），包装层不添加状态判定。
func TestStatusWriterHijackSemantics(t *testing.T) {
	t.Run("forwards to underlying", func(t *testing.T) {
		type hres struct{ err error }
		res := make(chan hres, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, rw, err := (&statusWriter{ResponseWriter: w}).Hijack()
			if err != nil {
				res <- hres{err}
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
			_ = rw.Flush()
			res <- hres{}
		}))
		defer srv.Close()
		resp, err := http.Get(srv.URL)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		require.Equal(t, "ok", string(b), "hijack 后裸写响应必须原样到达客户端（转发失败的信号）")
		require.NoError(t, (<-res).err, "Hijack 必须转发成功")
	})

	t.Run("errors when underlying lacks hijacker", func(t *testing.T) {
		rec := httptest.NewRecorder()
		_, _, err := (&statusWriter{ResponseWriter: rec}).Hijack()
		require.Error(t, err)
		require.Contains(t, err.Error(), "does not implement http.Hijacker")
	})
}

// TestStatusWriterUnwrapResponseController statusWriter.Unwrap 语义（
// 前置）：包装 statusWriter 后 http.ResponseController.SetWriteDeadline 必须
// 沿 Unwrap 链穿透到真实 writer——无 Unwrap 的包装层全链 ErrNotSupported，
// sserelay 的写侧 deadline 与 ctx 取消联动（半开客户端写卡死修复）在
// accessLog 包裹后直接失效。
func TestStatusWriterUnwrapResponseController(t *testing.T) {
	t.Run("SetWriteDeadline reaches underlying through statusWriter", func(t *testing.T) {
		wr := &deadlineRecorder{deadline: make(chan time.Time, 1)}
		err := http.NewResponseController(&statusWriter{ResponseWriter: wr}).SetWriteDeadline(time.Now())
		require.NoError(t, err)
		select {
		case dl := <-wr.deadline:
			require.False(t, dl.IsZero(), "deadline 必须原样穿透")
		default:
			t.Fatal("SetWriteDeadline 未穿透 statusWriter 到达底层 writer")
		}
	})

	t.Run("errors when underlying lacks SetWriteDeadline", func(t *testing.T) {
		sw := &statusWriter{ResponseWriter: httptest.NewRecorder()}
		err := http.NewResponseController(sw).SetWriteDeadline(time.Now())
		require.Error(t, err, "httptest.Recorder 无 SetWriteDeadline → ErrNotSupported（语义同底层不支持）")
	})
}

// deadlineRecorder 记录 SetWriteDeadline 调用的最小 writer（验证 Unwrap 链穿透）。
type deadlineRecorder struct {
	httptest.ResponseRecorder
	deadline chan time.Time
}

func (w *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	w.deadline <- t
	return nil
}

// TestStatusWriterFlushError statusWriter.FlushError 转发语义（§3.6）：
// 向内层转发；成功 flush 引发隐式 200 → 同步置 status/headersWritten（防
// recoverer 误判未写头）；底层单独 FlushError 失败原样返回且不置标志；不支持
// flush 的底层 → ErrNotSupported 且不置标志。
func TestStatusWriterFlushError(t *testing.T) {
	t.Run("success updates implicit 200", func(t *testing.T) {
		fw := &flushOnlyWriter{}
		sw := &statusWriter{ResponseWriter: fw}
		require.NoError(t, sw.FlushError())
		require.Equal(t, 1, fw.flushes, "必须向内层 flush")
		require.True(t, sw.headersWritten, "隐式写头必须同步置标志")
		require.Equal(t, http.StatusOK, sw.status)
	})
	t.Run("underlying FlushError error returned", func(t *testing.T) {
		boom := errors.New("flush boom")
		sw := &statusWriter{ResponseWriter: &flushErrWriter{err: boom}}
		require.ErrorIs(t, sw.FlushError(), boom)
		require.False(t, sw.headersWritten, "flush 失败不得置已写头标志")
	})
	t.Run("no flush support -> ErrNotSupported", func(t *testing.T) {
		sw := &statusWriter{ResponseWriter: plainNoFlush{}}
		require.ErrorIs(t, sw.FlushError(), http.ErrNotSupported)
		require.False(t, sw.headersWritten)
	})
}

type flushOnlyWriter struct{ flushes int }

func (w *flushOnlyWriter) Header() http.Header         { return http.Header{} }
func (w *flushOnlyWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *flushOnlyWriter) WriteHeader(int)             {}
func (w *flushOnlyWriter) Flush()                      { w.flushes++ }

type flushErrWriter struct{ err error }

func (w *flushErrWriter) Header() http.Header         { return http.Header{} }
func (w *flushErrWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *flushErrWriter) WriteHeader(int)             {}
func (w *flushErrWriter) FlushError() error           { return w.err }

type plainNoFlush struct{}

func (plainNoFlush) Header() http.Header         { return http.Header{} }
func (plainNoFlush) Write(p []byte) (int, error) { return len(p), nil }
func (plainNoFlush) WriteHeader(int)             {}

// TestOutputThroughStatusWriterFlushError 真实包装层集成（statusWriter → Output）：
// sserelay 的可返错 flush 探测链必须命中 statusWriter.FlushError（而非被包装层
// 吞掉）。Write 成功但内层 FlushError 失败 → Output 置 writeFailed、取消上游；
// 字节已过底层写边界（businessSent=true）但不推进可见调度。
func TestOutputThroughStatusWriterFlushError(t *testing.T) {
	boom := errors.New("flush boom")
	sw := &statusWriter{ResponseWriter: &flushErrWriter{err: boom}}
	var canceled atomic.Bool
	out := sserelay.NewOutput(sw, 0, sserelay.OutputOptions{Cancel: func() { canceled.Store(true) }})
	defer out.Release()

	_, err := out.WriteFrame([]byte("data: x\n\n"))
	require.ErrorIs(t, err, boom, "包装层 FlushError 必须被探测链命中并返错")
	require.True(t, out.WriteFailed())
	require.ErrorIs(t, out.IOErr(), boom)
	require.True(t, canceled.Load(), "flush 失败必须取消上游 ctx")
	require.True(t, out.BusinessFrameSent(), "字节已过底层写边界（Write 成功）→ 真实下行")
}

// --- recoverer：debug.Stack + 已写头静默关连接（受益面仅 SSE） ---

// 未写头 panic → 500 JSON 照旧（行为不变）。
func TestRecovererUnwrittenHeaders(t *testing.T) {
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom before headers")
	})
	s := NewServer(Options{MaxInflight: 1024, AIHandler: ai})
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "{\"error\":\"internal error\"}\n", rec.Body.String(), "未写头 → 500 JSON 照旧")
}

// SSE 已写头后 panic → 流不被 500 JSON 污染（recorder 面断言 body 纯 SSE
// 字节；HTTP 状态保持 200）。
func TestRecovererSSENotPolluted(t *testing.T) {
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"ok\":true}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic("sse panic after headers")
	})
	s := NewServer(Options{MaxInflight: 1024, AIHandler: ai})
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "SSE 已写头 → 状态保持已写值")
	require.Equal(t, "data: {\"ok\":true}\n\n", rec.Body.String(), "流必须零污染（无 500 JSON 追加）")
	require.NotContains(t, rec.Body.String(), "internal error")
}

// SSE 已写头后 panic → 真实连接被关闭（对端读到异常截断而非干净流尾）且无
// 500 JSON 字节（受益面仅 SSE——Minor 6：WS/Hijack 面本就不污染，测试只
// 断言 SSE）。
func TestRecovererSSEConnectionClosed(t *testing.T) {
	ai := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"ok\":true}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic("sse panic after headers")
	})
	s := NewServer(Options{MaxInflight: 1024, AIHandler: ai})
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/v1/chat/completions")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.Equal(t, "data: {\"ok\":true}\n\n", string(body), "流零污染")
	require.Error(t, err, "已写头 + panic → 连接被关闭：读取以异常终止而非干净 EOF")
	require.False(t, errors.Is(err, io.EOF), "必须非干净流尾（关闭连接语义：无终结 chunk）")
}

// TestSupplierMountPrecedence /api/user/supplier/* 更具体的静态前缀优先于
// /api/user/*（供应商面挂载不与用户面冲突）。
func TestSupplierMountPrecedence(t *testing.T) {
	userH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	supH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusCreated) })
	s := NewServer(Options{UserHandler: userH, SupplierHandler: supH})

	req := httptest.NewRequest(http.MethodGet, "/api/user/supplier/accounts", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, "供应商面路径必须由 SupplierHandler 处理")

	req2 := httptest.NewRequest(http.MethodGet, "/api/user/keys", nil)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code, "其余 /api/user/* 由 UserHandler 处理")
}
