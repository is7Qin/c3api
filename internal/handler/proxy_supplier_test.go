// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// M4c 门禁（impl-brief-proxy-pool-m4c §3 + spec-proxy-pool §3.6/§6.2 第 5 条）：
// **代理池供应商面** `/api/user/supplier/proxies` 的六个 op，走**真实链路**
// （`NewSupplierSurface`：RequireIdentity → RequireRole → SupplierScopeInject → 生成的
// supplier 路由 → 类型化直调管理面 AdminAPI handler → service → 仓储）。
//
// 纪律：
//   - 只用 require（不用 assert）；不并行（fakeStore 是共享可变状态）；
//   - **越域一律 404**：不是 403——404 不泄露「别人有这条代理」；
//   - 断言「没有副作用」时**再读一次**（响应码绿灯不代表数据没被改）；
//   - 不赌墙钟：探测只断言「非 null」。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
)

// 两个供应商 uid：77 = 被测主体，88 = 另一个租户。
const (
	supplierUIDM4c = int64(77)
	otherUIDM4c    = int64(88)
)

// proxySupplierHarness 供应商面 + 管理面共用的同一份 store：管理面负责准备「平台代理」
// 与账号绑定，供应商面是被测对象。
type proxySupplierHarness struct {
	store    *fakeStore
	svc      *service.Service
	supplier http.Handler
	iss      *auth.Issuer
}

func newProxySupplierHarness(t *testing.T) *proxySupplierHarness {
	t.Helper()
	store := newFakeStore()
	svc := service.New(service.Deps{
		Store: store, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Publisher: nil, RuleReload: nil, Auth: &fakeKeys{}, Log: nil, EmailCodeStore: store,
	})
	api := New(svc)
	iss := auth.NewIssuer("s")
	users := fakeUsers{sn: domain.UserSnapshot{Status: domain.UserStatusActive, Role: domain.RoleSupplier}}
	return &proxySupplierHarness{
		store:    store,
		svc:      svc,
		supplier: NewSupplierSurface(api, iss, fakeSnapshot{fakeUsers: users, fakeMgmt: fakeMgmt{}}),
		iss:      iss,
	}
}

// call 以 uid 的身份打一次供应商面（JWT 由 iss 真签，作用域由中间件注入）。
func (h *proxySupplierHarness) call(t *testing.T, uid int64, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	tok, err := h.iss.Issue(uid, "s@example.com", string(domain.RoleSupplier), 0)
	require.NoError(t, err)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, SupplierSurfaceBaseURL+path, http.NoBody)
	} else {
		req = httptest.NewRequest(method, SupplierSurfaceBaseURL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.supplier.ServeHTTP(rec, req)
	return rec
}

// supplierCtx 某个供应商的作用域 ctx（校验落库事实用；与中间件注入的形状一致）。
func supplierCtx(uid int64) context.Context {
	return domain.WithAccountScope(context.Background(), domain.SupplierAccountScope(uid))
}

// readProxyAs 以某供应商的作用域读一条（越域 ⇒ 报错，镜像真实仓库的 ErrNotFound）。
func (h *proxySupplierHarness) readProxyAs(t *testing.T, uid, id int64) (domain.Proxy, error) {
	t.Helper()
	return h.store.GetProxy(supplierCtx(uid), id)
}

// createPlatformProxy 走**管理面**（无 scope ⇒ owner_uid IS NULL）建平台代理。
func (h *proxySupplierHarness) createPlatformProxy(t *testing.T, name string) int64 {
	t.Helper()
	id, err := h.svc.CreateProxy(context.Background(), service.ProxyInput{
		Name: name, Scheme: domain.ProxySchemeSOCKS5, Host: "platform.example.com", Port: 1080,
	})
	require.NoError(t, err)
	return id
}

// createSupplierProxy 走供应商面建一条自己的代理并返回 id（其余用例的前置）。
func (h *proxySupplierHarness) createSupplierProxy(t *testing.T, uid int64, name string) int64 {
	t.Helper()
	rec := h.call(t, uid, http.MethodPost, "/proxies",
		`{"name":"`+name+`","scheme":"socks5","host":"`+name+`.example.com","port":1080}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeProxyBody(t, rec)
	id, ok := got["id"].(float64)
	require.True(t, ok, "创建响应必含 id：%v", got)
	return int64(id)
}

// TestSupplierProxyCreateOwnedByJWT ① 建 → 落库 owner = JWT 本人（读回 owner_uid 等于
// 自己），密码永不出；管理面（无 scope）仍看得到全部且回显归属（§3.6）。
func TestSupplierProxyCreateOwnedByJWT(t *testing.T) {
	h := newProxySupplierHarness(t)

	rec := h.call(t, supplierUIDM4c, http.MethodPost, "/proxies",
		`{"name":"office","scheme":"SOCKS5","host":"px.example.com","port":1080,
			"username":"u1","password":"p1","remark":"hk"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decodeProxyBody(t, rec)
	requireNoPasswordKey(t, got)

	// 归属**只由作用域决定**：响应与落库都必须等于 JWT 本人。
	require.Equal(t, float64(supplierUIDM4c), got["owner_uid"],
		"供应商面创建的条目 owner_uid 必须等于 JWT 本人：%v", got)
	id, ok := got["id"].(float64)
	require.True(t, ok, "创建响应必含 id：%v", got)

	row, err := h.readProxyAs(t, supplierUIDM4c, int64(id))
	require.NoError(t, err)
	require.NotNil(t, row.OwnerUID)
	require.Equal(t, supplierUIDM4c, *row.OwnerUID, "落库 owner 必须是 JWT 本人（不是 body 能指定的）")
	require.Equal(t, "office", row.Name)
	require.Equal(t, "p1", row.Password, "凭据落库（读面仍不回显密码）")

	// 管理面视角：看得到这条，且 owner_uid 回显 = 该供应商（§3.6 管理员可见全部）。
	all, _, err := h.svc.ListProxies(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.NotNil(t, all[0].OwnerUID)
	require.Equal(t, supplierUIDM4c, *all[0].OwnerUID)
}

// TestSupplierProxyListScopedToOwner ② 列表只出自己的：管理员建的平台代理与别的供应商的
// 都不出现（平台池不是公共池）。
func TestSupplierProxyListScopedToOwner(t *testing.T) {
	h := newProxySupplierHarness(t)
	h.createPlatformProxy(t, "platform")
	h.createSupplierProxy(t, otherUIDM4c, "others")
	h.createSupplierProxy(t, supplierUIDM4c, "mine")

	rowsOf := func(uid int64) []string {
		rec := h.call(t, uid, http.MethodGet, "/proxies", "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body struct {
			Rows []map[string]any `json:"rows"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
		out := make([]string, 0, len(body.Rows))
		for _, row := range body.Rows {
			out = append(out, row["name"].(string))
			require.Equal(t, float64(uid), row["owner_uid"], "列表里每一条的归属都必须是本人")
		}
		return out
	}
	require.Equal(t, []string{"mine"}, rowsOf(supplierUIDM4c),
		"平台代理与别的供应商的都不出现")
	require.Equal(t, []string{"others"}, rowsOf(otherUIDM4c))

	// 管理面仍是全量（作用域缺省 = 全部）。
	all, _, err := h.svc.ListProxies(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, all, 3)
}

func TestProxyListWindowPG(t *testing.T) {
	repos, _ := probePGBase(t)
	api := New(probePGService(t, repos, &probeStub{}))
	admin, supplier := Handler(api), api.SupplierSurfaceHandler()
	ctx := context.Background()
	mine, other := supplierCtx(supplierUIDM4c), supplierCtx(otherUIDM4c)
	add := func(scope context.Context, name, host string, enabled bool) int64 {
		t.Helper()
		id, err := repos.CreateProxy(scope, repository.ProxyCreate{ProxyFields: repository.ProxyFields{
			Name: name, Scheme: domain.ProxySchemeHTTP, Host: host, Port: 8080, Enabled: enabled, Remark: "not-searched",
		}})
		require.NoError(t, err)
		return id
	}
	first := add(mine, "North", "a.example", false)
	for i := range 199 {
		add(mine, fmt.Sprintf("row-%d", i), "b.example", true)
	}
	last := add(mine, "end", "north.example", true)
	require.NoError(t, repos.DeleteProxy(mine, add(mine, "deleted", "north.example", true)))
	foreign := add(other, "North", "a.example", true)
	platform := add(ctx, "North", "a.example", true)

	for _, tc := range []struct {
		name   string
		router http.Handler
		scope  context.Context
		path   string
	}{
		{"supplier", supplier, mine, SupplierSurfaceBaseURL + "/proxies"},
		{"admin", admin, ctx, "/proxies"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			get := func(query string, status int) *httptest.ResponseRecorder {
				t.Helper()
				rec := httptest.NewRecorder()
				tc.router.ServeHTTP(rec, httptest.NewRequestWithContext(tc.scope, http.MethodGet, tc.path+query, nil))
				require.Equal(t, status, rec.Code, query)
				return rec
			}
			page := func(query string, total, size int) []Proxy {
				t.Helper()
				rec := get(query, http.StatusOK)
				var body struct {
					Rows  []Proxy
					Total int
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
				require.NotNil(t, body.Rows)
				require.Equal(t, size, len(body.Rows), query)
				require.Equal(t, total, body.Total, query)
				return body.Rows
			}
			if tc.name == "supplier" {
				rows := page("?limit=1&offset=1&search=+NoRt+", 2, 1)
				require.Equal(t, first, rows[0].Id)
				require.False(t, rows[0].Enabled)
				require.Equal(t, last, page("?search=north", 2, 2)[0].Id)
				page("?offset=2&search=north", 2, 0)
				page("?search=not-searched", 0, 0)
				require.Equal(t, last, page("?search=+", 201, 20)[0].Id)
				require.Equal(t, last, page("?search=", 201, 20)[0].Id)
				require.Equal(t, first, page("?offset=200", 201, 1)[0].Id)
				page("?limit=999", 201, 200)
				rows = page("", 201, 201)
				require.Equal(t, first, rows[0].Id)
				require.Equal(t, last, rows[200].Id)
			} else {
				rows := page("?limit=2&search=north", 4, 2)
				require.Equal(t, platform, rows[0].Id)
				require.Equal(t, foreign, rows[1].Id)
				require.Equal(t, first, page("", 203, 203)[0].Id)
			}
			for _, query := range []string{"?limit=-1", "?limit=0", "?offset=-1", "?offset=x", "?limit=x"} {
				get(query, http.StatusBadRequest)
			}
		})
	}
}

// TestSupplierProxyCrossScopeIs404 ③ 取/改/删/探测**别人的**或**平台代理** ⇒ 404，且
// **不产生任何副作用**（再读仍是原值）；不存在的 id 同样是 404（不泄露存在性差异）。
func TestSupplierProxyCrossScopeIs404(t *testing.T) {
	h := newProxySupplierHarness(t)
	platformID := h.createPlatformProxy(t, "platform")
	otherID := h.createSupplierProxy(t, otherUIDM4c, "others")

	cases := []struct {
		name string
		id   int64
		body string // PUT 的 body（其它方法为空）
	}{
		{"平台代理", platformID, `{"name":"hijacked","scheme":"http","host":"evil.example.com","port":8080}`},
		{"别人的私池", otherID, `{"name":"hijacked","scheme":"http","host":"evil.example.com","port":8080}`},
		{"不存在", 90001, `{"name":"hijacked","scheme":"http","host":"evil.example.com","port":8080}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			suffix := "/" + strconv.FormatInt(tc.id, 10)
			for _, c := range []struct{ method, path, body string }{
				{http.MethodGet, "/proxies" + suffix, ""},
				{http.MethodPut, "/proxies" + suffix, tc.body},
				{http.MethodDelete, "/proxies" + suffix, ""},
				{http.MethodPost, "/proxies" + suffix + "/probe", ""},
			} {
				rec := h.call(t, supplierUIDM4c, c.method, c.path, c.body)
				require.Equal(t, http.StatusNotFound, rec.Code,
					"%s %s 越域必须 404（不泄露存在性）：%s", c.method, c.path, rec.Body.String())
			}
		})
	}

	// 无副作用：平台代理与别人的条目都还是原值，且没被探测过。
	adminRows, _, err := h.svc.ListProxies(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, adminRows, 2)
	for _, row := range adminRows {
		require.NotEqual(t, "hijacked", row.Name, "越域 PUT 不得改到别人的条目")
		require.Nil(t, row.LastProbeAt, "越域 probe 不得写探测列")
	}
	other, err := h.readProxyAs(t, otherUIDM4c, otherID)
	require.NoError(t, err)
	require.Equal(t, "others", other.Name)
	require.Equal(t, "others.example.com", other.Host)
	require.Nil(t, other.LastProbeAt, "越域 probe 不得产生任何副作用")
}

// TestSupplierProxyDeleteSoftDeletes ④ 删除自己的 ⇒ 200 + `deleted=true`，此后本主
// 单取/再删一律 404（软删 = 视同不存在）。
//
// **解绑连坐的范围不在本层**（C2/S8）：私池代理解绑其主自己的账号、平台代理解绑所有
// 引用，是仓储同事务的职责——门禁 `TestPGDeletePrivateProxyUnbindScope`。替身里那套
// 连坐模拟是第二套数据库，已删；handler 面能证的只有软删语义与作用域可见性。
func TestSupplierProxyDeleteSoftDeletes(t *testing.T) {
	h := newProxySupplierHarness(t)
	proxyID := h.createSupplierProxy(t, supplierUIDM4c, "private")

	// 另一个租户看不到这条（作用域过滤仍在本层：越域一律 404）。
	rec := h.call(t, otherUIDM4c, http.MethodGet, "/proxies/"+strconv.FormatInt(proxyID, 10), "")
	require.Equal(t, http.StatusNotFound, rec.Code, "越域不可见（404 不泄漏存在性）：%s", rec.Body.String())

	rec = h.call(t, supplierUIDM4c, http.MethodDelete, "/proxies/"+strconv.FormatInt(proxyID, 10), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	deleted := decodeProxyBody(t, rec)
	require.Equal(t, true, deleted["deleted"])

	// 软删后本主也读不到（= 「软删视同不存在」）。
	_, err := h.readProxyAs(t, supplierUIDM4c, proxyID)
	require.Error(t, err)
	rec = h.call(t, supplierUIDM4c, http.MethodGet, "/proxies/"+strconv.FormatInt(proxyID, 10), "")
	require.Equal(t, http.StatusNotFound, rec.Code)
}

// TestSupplierProxyProbeUnreachable ⑤ 拨不通不是 API 错误：仍 200 + last_probe_ok=false
// + 已脱敏错误文本。
//
// 地址取 `blackhole.invalid`：RFC 6761 保留域，任何解析器都返回 NXDOMAIN ⇒ 拨测
// **确定性地**失败（`dialProxyAddr` 只做 DialContext+Close，"连上即通"，所以判据必须是
// 「名字解析不出来」而不是「IP 上没有主机」）。
//
// 曾经用 `240.0.0.1:9`（Class E 保留段）：它**不在**供应商私网判据里，曾经以为"没有
// 路由 ⇒ 必然拨不通"，但那是一条**环境假设**而不是协议事实——在会接管出栈连接的宿主/
// 沙箱上 SYN 被本地替身应答并 close，用例就把「拨得通」当结论（2026-12 本机复现：
// last_probe_ok=true）。同理刻意不用 192.0.2.0/24 之类的 TEST-NET：那只是"通常"无主机。
// 域名的判据面也顺带被证明与 IP 字面量一致：`supplierForbiddenEgressHost` 对域名放行、
// `normalizeProxyHost` 放行 ⇒ 创建 200，拨测必失败。
func TestSupplierProxyProbeUnreachable(t *testing.T) {
	h := newProxySupplierHarness(t)
	rec := h.call(t, supplierUIDM4c, http.MethodPost, "/proxies",
		`{"name":"blackhole","scheme":"http","host":"blackhole.invalid","port":9}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	id := int64(decodeProxyBody(t, rec)["id"].(float64))

	rec = h.call(t, supplierUIDM4c, http.MethodPost, "/proxies/"+strconv.FormatInt(id, 10)+"/probe", "")
	require.Equal(t, http.StatusOK, rec.Code, "拨不通不是 API 错误：%s", rec.Body.String())
	got := decodeProxyBody(t, rec)
	requireNoPasswordKey(t, got)
	require.Equal(t, false, got["last_probe_ok"])
	require.NotNil(t, got["last_probe_at"], "探测后必须回显探测时刻")
	probeErr, ok := got["last_probe_error"].(string)
	require.True(t, ok, "失败探测必须回显错误文本：%v", got)
	require.NotEmpty(t, probeErr)
}

// TestSupplierProxyRejectsPrivateHosts ⑥ 供应商建/改到私网、回环、链路本地、云元数据地址
// ⇒ 400（那是一个免费的内网穿透跳板）；**管理面仍可建内网出口**（内网拨测/专线是合理
// 需求）——判据只在「供应商」分支生效。
func TestSupplierProxyRejectsPrivateHosts(t *testing.T) {
	h := newProxySupplierHarness(t)
	for _, host := range []string{"10.0.0.1", "127.0.0.1", "169.254.169.254", "localhost"} {
		rec := h.call(t, supplierUIDM4c, http.MethodPost, "/proxies",
			`{"name":"inner","scheme":"http","host":"`+host+`","port":8080}`)
		require.Equal(t, http.StatusBadRequest, rec.Code,
			"供应商建 %s 必须 400（私网拒绝）：%s", host, rec.Body.String())
	}
	// 创建面拦住了还不够：改地址必须同判据（否则「先建公网名、再改成 127.0.0.1」就是绕过通路）。
	id := h.createSupplierProxy(t, supplierUIDM4c, "public")
	rec := h.call(t, supplierUIDM4c, http.MethodPut, "/proxies/"+strconv.FormatInt(id, 10),
		`{"name":"public","scheme":"http","host":"127.0.0.1","port":8080}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "改地址同样拒私网：%s", rec.Body.String())

	// 对照：管理面（无 scope）建内网出口照旧允许。
	_, err := h.svc.CreateProxy(context.Background(), service.ProxyInput{
		Name: "lan", Scheme: domain.ProxySchemeHTTP, Host: "10.0.0.1", Port: 3128,
	})
	require.NoError(t, err, "管理员建内网出口是合理需求（判据只在供应商分支生效）")
}

// TestSupplierProxyConflictIsMapped 409 只验证**映射**：名字唯一的语义（唯一域 =
// 每归属：同供应商内重名冲突、跨供应商可同名、平台池自成一组、软删不释放名字）由
// 仓储的部分唯一索引裁决——门禁 `TestPGProxyNameUnique`（C2/S8 把替身里那套"每归属
// 唯一"模拟删掉了，它本来是第二套数据库）。
//
// 本层仍能证两件事：① 仓储回 ErrConflict ⇒ 409（建面与改面各一次）；② 列表按归属
// 隔离（作用域过滤保留在替身里，那是"中间件注入 → 仓储谓词"的接缝）。
func TestSupplierProxyConflictIsMapped(t *testing.T) {
	h := newProxySupplierHarness(t)

	// ① 建面：仓储冲突 ⇒ 409（不是 500，也不是 400）。
	h.store.proxyCreateErr = fmt.Errorf("%w: name=%q", repository.ErrConflict, "dup")
	rec := h.call(t, supplierUIDM4c, http.MethodPost, "/proxies",
		`{"name":"dup","scheme":"http","host":"dup.example.com","port":8080}`)
	require.Equal(t, http.StatusConflict, rec.Code, "仓储冲突必须映射成 409：%s", rec.Body.String())
	h.store.proxyCreateErr = nil

	// ② 改面：同样只验映射。
	otherID := h.createSupplierProxy(t, supplierUIDM4c, "second")
	h.store.proxyUpdateErr = fmt.Errorf("%w: name=%q", repository.ErrConflict, "dup")
	rec = h.call(t, supplierUIDM4c, http.MethodPut, "/proxies/"+strconv.FormatInt(otherID, 10),
		`{"name":"dup","scheme":"http","host":"second.example.com","port":8080}`)
	require.Equal(t, http.StatusConflict, rec.Code, "改名的仓储冲突同样 409：%s", rec.Body.String())
	h.store.proxyUpdateErr = nil

	// ③ 列表隔离：两个租户各自只看到自己的条目（同名互不干扰）。
	h.createSupplierProxy(t, otherUIDM4c, "dup")
	namesOf := func(uid int64) []string {
		rec := h.call(t, uid, http.MethodGet, "/proxies", "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var body struct {
			Rows []map[string]any `json:"rows"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		out := make([]string, 0, len(body.Rows))
		for _, row := range body.Rows {
			require.Equal(t, float64(uid), row["owner_uid"], "只能看到自己的条目")
			out = append(out, row["name"].(string))
		}
		return out
	}
	require.Equal(t, []string{"second"}, namesOf(supplierUIDM4c))
	require.Equal(t, []string{"dup"}, namesOf(otherUIDM4c), "别人的同名条目不出现在这里")
}

// TestSupplierProxyBodyCannotSetOwner 供应商面**不接受** `owner_uid`：写模型 ProxyConfig
// 里根本没有这个字段，而 `httpface.Decode` 是 `DisallowUnknownFields` ⇒ 带它进 body 直接
// 400（比「静默忽略」更强：归属不可能被写体影响）。落库归属的唯一来源是作用域，见
// TestSupplierProxyCreateOwnedByJWT。
func TestSupplierProxyBodyCannotSetOwner(t *testing.T) {
	h := newProxySupplierHarness(t)
	rec := h.call(t, supplierUIDM4c, http.MethodPost, "/proxies",
		`{"name":"forge","scheme":"http","host":"forge.example.com","port":8080,"owner_uid":88}`)
	require.Equal(t, http.StatusBadRequest, rec.Code,
		"写体出现 owner_uid 必须拒绝（归属只能由作用域决定）：%s", rec.Body.String())
	require.Empty(t, h.store.proxies, "被拒的请求不得落库")

	id := h.createSupplierProxy(t, supplierUIDM4c, "ok")
	rec = h.call(t, supplierUIDM4c, http.MethodPut, "/proxies/"+strconv.FormatInt(id, 10),
		`{"name":"ok","scheme":"http","host":"ok.example.com","port":8080,"owner_uid":88}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, "更新面同样不接受 owner_uid：%s", rec.Body.String())

	row, err := h.readProxyAs(t, supplierUIDM4c, id)
	require.NoError(t, err)
	require.NotNil(t, row.OwnerUID)
	require.Equal(t, supplierUIDM4c, *row.OwnerUID, "归属不得被写体改动")
}
