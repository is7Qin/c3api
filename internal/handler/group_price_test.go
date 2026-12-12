// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// group_price_test.go：分组级价格覆盖管理面 4 端点的契约验收（spec group-price-override
// §9.1 / §12.1 handler 行）：
//
//   - 路由：/api/admin/groups/{id}/prices 与 /prices/entry（相对 path key + BaseURL 单前缀）；
//   - 4 端点 200/400/404；`rules` 三态（缺失/null → 400；[] → 删除覆盖 200；非空 → 替换）；
//   - seq 缺失/重复 → 400（service ③b）；mode 投影（基底存在时 GET 返回 Mode=null）；
//   - 响应 PascalCase（Model/Mode/Rules，规则字段与 PriceVariant 同款）；
//   - 无分页列表（稀疏集合 {Rows}）；USD 正常值 ↔ 毫分换算在 handler 边界完成。
//
// 测试纪律：只用 require、无 t.Parallel、无 time.Sleep。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

// newGroupPriceAPI 构造隔离的 handler 测试面（真实 service + fakeStore）并返回路由。
// 鉴权在 server 层（adminAuth）；本包契约测试直接打 Router，不重复覆盖鉴权。
func newGroupPriceAPI(t *testing.T) (*fakeStore, http.Handler, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	fs := newFakeStore()
	svc := service.New(service.Deps{
		Store: fs, Scheduler: fakeSched{}, Invalidate: service.NopInvalidator{},
		Publisher: nil, RuleReload: nil, Auth: &fakeKeys{}, Log: nil, EmailCodeStore: fs,
	})
	router := chi.NewRouter()
	router.Mount("/", New(svc).Router())
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	return fs, router, do
}

// gpoCreateGroup 建一个活跃组并返回 id。
func gpoCreateGroup(t *testing.T, fs *fakeStore, name string) int64 {
	t.Helper()
	g, err := fs.CreateGroup(context.Background(), &domain.Group{Name: name, Visibility: domain.GroupVisibilityPublic})
	require.NoError(t, err)
	return g.ID
}

// gpoSeedBase 在 fakeStore 价格表里放一条全局基底（handler 读面 Mode 投影 / 写面 ④a 用）。
func gpoSeedBase(fs *fakeStore, model string) {
	fs.priceEntries[model] = &domain.PriceEntry{
		Model: model, Mode: domain.PriceModeToken,
		InputPerM: new(int64(100000)), OutputPerM: new(int64(200000)),
		Source: domain.PricingSourceManual,
	}
}

// gpoSeedGroupOverride 直填「库内」覆盖（读面投影用）。
func gpoSeedGroupOverride(fs *fakeStore, groupID int64, ov *domain.GroupPriceOverride) {
	if fs.groupPriceOverrides[groupID] == nil {
		fs.groupPriceOverrides[groupID] = make(map[string]*domain.GroupPriceOverride)
	}
	fs.groupPriceOverrides[groupID][ov.Model] = ov
}

func gpoEntryPath(groupID int64, model string) string {
	return "/api/admin/groups/" + strconv.FormatInt(groupID, 10) + "/prices/entry?model=" + url.QueryEscape(model)
}

func gpoListPath(groupID int64) string {
	return "/api/admin/groups/" + strconv.FormatInt(groupID, 10) + "/prices"
}

// TestGroupPriceOverrideContract PUT/GET/DELETE 四端点主流程 + 三态 + 响应形状。
func TestGroupPriceOverrideContract(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	gid := gpoCreateGroup(t, fs, "gpo-h")

	// --- PUT：无全局基底的自立价（mode + 完整无条件规则；USD 正常值） ---
	rec := do(http.MethodPut, gpoEntryPath(gid, "gpo-new"), `{
		"mode":"token",
		"rules":[{"seq":1,"set_input_per_m":1.5,"set_output_per_m":3}]
	}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	// 响应 PascalCase（Model/Mode/Rules），无 snake_case 泄漏。
	require.Contains(t, raw, "Model")
	require.Contains(t, raw, "Mode")
	require.Contains(t, raw, "Rules")
	require.NotContains(t, raw, "model")
	var created GroupPriceOverride
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.Equal(t, "gpo-new", created.Model)
	require.NotNil(t, created.Mode)
	require.Equal(t, GroupPriceOverrideModeToken, *created.Mode)
	require.Len(t, created.Rules, 1)
	require.Equal(t, "gpo-new", created.Rules[0].Model)
	require.Equal(t, 1, created.Rules[0].Seq)
	require.NotNil(t, created.Rules[0].SetInputPerM)
	require.Equal(t, 1.5, *created.Rules[0].SetInputPerM)
	require.Equal(t, 3.0, *created.Rules[0].SetOutputPerM)

	// 库内：USD → 单位（×domain.MoneyUnitsPerUSD）换算正确。
	stored, err := fs.GetGroupPriceOverride(context.Background(), gid, "gpo-new")
	require.NoError(t, err)
	require.NotNil(t, stored.Mode)
	require.Equal(t, domain.PriceModeToken, *stored.Mode)
	require.Equal(t, int64(1_500_000_000), *stored.Rules[0].SetInputPerM, "1.5 USD/1M → 1.5e9 单位/1M")
	// I1：PUT 响应是持久化回读（repository.Replace 同事务回读），规则时间戳非零。
	require.False(t, created.Rules[0].CreatedAt.IsZero(), "PUT 回显 created_at 不得为零值（I1）")
	require.False(t, created.Rules[0].UpdatedAt.IsZero(), "PUT 回显 updated_at 不得为零值（I1）")

	// --- GET 单查：200 + 同形状（时间戳与 PUT 回显逐字段一致） ---
	rec = do(http.MethodGet, gpoEntryPath(gid, "gpo-new"), "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var got GroupPriceOverride
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, "gpo-new", got.Model)
	require.NotNil(t, got.Mode)
	require.Len(t, got.Rules, 1)
	require.Equal(t, created.Rules[0].CreatedAt, got.Rules[0].CreatedAt, "PUT 与 GET 的 created_at 必须一致（I1）")
	require.Equal(t, created.Rules[0].UpdatedAt, got.Rules[0].UpdatedAt, "PUT 与 GET 的 updated_at 必须一致（I1）")

	// --- GET 列表：稀疏 {Rows}，无分页字段 ---
	rec = do(http.MethodGet, gpoListPath(gid), "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var listRaw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listRaw))
	require.Contains(t, listRaw, "Rows")
	require.NotContains(t, listRaw, "total")
	var list GroupPriceOverrideListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Rows, 1)
	require.Equal(t, "gpo-new", list.Rows[0].Model)

	// --- GET 无覆盖：200 空结构 {Model, Mode:null, Rules:[]}（不是 404） ---
	rec = do(http.MethodGet, gpoEntryPath(gid, "gpo-missing"), "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"Model":"gpo-missing","Mode":null,"Rules":[]}`, rec.Body.String())
	var empty GroupPriceOverride
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &empty))
	require.Nil(t, empty.Mode)
	require.Empty(t, empty.Rules)

	// --- DELETE：200 {"deleted":true}；再 GET 回空结构（幂等所在 service 已测） ---
	rec = do(http.MethodDelete, gpoEntryPath(gid, "gpo-new"), "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"deleted":true}`, rec.Body.String())
	rec = do(http.MethodGet, gpoEntryPath(gid, "gpo-new"), "")
	require.Equal(t, 200, rec.Code)
	require.JSONEq(t, `{"Model":"gpo-new","Mode":null,"Rules":[]}`, rec.Body.String())
}

// TestGroupPriceOverrideRulesTriState `rules` 三态：缺失/null → 400；[] → 删除覆盖 200。
func TestGroupPriceOverrideRulesTriState(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	gid := gpoCreateGroup(t, fs, "gpo-tri")

	// 缺失 → 400
	rec := do(http.MethodPut, gpoEntryPath(gid, "gpo-tri-model"), `{"mode":"token"}`)
	require.Equal(t, 400, rec.Code, rec.Body.String())
	require.Contains(t, errMsg(t, rec), "rules")
	// 显式 null → 400
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-tri-model"), `{"mode":"token","rules":null}`)
	require.Equal(t, 400, rec.Code, rec.Body.String())
	// [] → 删除（先写一条再删）
	// mode 非法值：handler 不校验 enum（生成的 Go 类型是 string 别名，无运行期
	// 校验）——唯一强制点是 service ④b（仅「基底缺失」时判 mode 合法性）。这里
	// 模型无基底，故非法 mode 由 service 400；基底存在时同值会被忽略/归一（见
	// TestGroupPriceOverrideModeProjection）。
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-tri-model"),
		`{"mode":"text","rules":[{"seq":1,"set_input_per_m":1,"set_output_per_m":2}]}`)
	require.Equal(t, 400, rec.Code, "基底缺失时非法 mode 由 service ④b 拒绝")
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-tri-model"),
		`{"mode":"token","rules":[{"seq":1,"set_input_per_m":1,"set_output_per_m":2}]}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-tri-model"), `{"rules":[]}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"Model":"gpo-tri-model","Mode":null,"Rules":[]}`, rec.Body.String())
	storedList, err := fs.ListGroupPriceOverrides(context.Background(), gid)
	require.NoError(t, err)
	require.Empty(t, storedList)
}

// TestGroupPriceOverrideSeqValidation seq 缺失/重复 → 400（service ③b；不依赖 repo 500）。
func TestGroupPriceOverrideSeqValidation(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	gid := gpoCreateGroup(t, fs, "gpo-seq")
	gpoSeedBase(fs, "gpo-seq-base")

	// seq 缺失 → service 视为 0 → 400。
	rec := do(http.MethodPut, gpoEntryPath(gid, "gpo-seq-base"), `{"rules":[{"multiplier":0.8}]}`)
	require.Equal(t, 400, rec.Code, rec.Body.String())
	require.Contains(t, errMsg(t, rec), "seq")
	// seq 重复 → 400。
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-seq-base"),
		`{"rules":[{"seq":2,"multiplier":0.8},{"seq":2,"set_output_per_m":1}]}`)
	require.Equal(t, 400, rec.Code, rec.Body.String())
	require.Contains(t, errMsg(t, rec), "duplicate")
	// 合法：base 存在 + 稀疏规则 + mult → 200。
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-seq-base"),
		`{"rules":[{"seq":1,"multiplier":0.8}]}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var got GroupPriceOverride
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Rules, 1)
	require.NotNil(t, got.Rules[0].Multiplier)
	require.Equal(t, 0.8, *got.Rules[0].Multiplier)
}

// TestGroupPriceOverrideModeProjection mode 投影（§4.4.8/§9.1）：基底存在时读面
// Mode=null（陈旧值被忽略），基底缺失时保留；下次 PUT 写库归一 NULL。
func TestGroupPriceOverrideModeProjection(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	gid := gpoCreateGroup(t, fs, "gpo-mode")
	gpoSeedBase(fs, "gpo-mode-base")
	// 陈旧自立价：基底已存在但库内 mode 残留（§4.4.8 允许的状态）。
	gpoSeedGroupOverride(fs, gid, &domain.GroupPriceOverride{
		GroupID: gid, Model: "gpo-mode-base", Mode: new(domain.PriceModeImage),
		Rules: []*domain.PriceVariant{{Seq: 1, SetInputPerM: new(int64(7))}},
	})

	// 单查：DB 基底权威 ⇒ Mode null。
	rec := do(http.MethodGet, gpoEntryPath(gid, "gpo-mode-base"), "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var got GroupPriceOverride
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Nil(t, got.Mode, "基底存在 ⇒ 单查 Mode=null")
	require.Len(t, got.Rules, 1)

	// 列表单快照投影：先经真实写面把快照 load 一次（写另一个模型触发统一重载），
	// 此时快照里 gpo-mode-base 的 DB 行仍是陈旧 mode=image（刚才的单查/写面没碰它）。
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-mode-other"),
		`{"mode":"token","rules":[{"seq":1,"set_input_per_m":9,"set_output_per_m":10}]}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	stored, err := fs.GetGroupPriceOverride(context.Background(), gid, "gpo-mode-base")
	require.NoError(t, err)
	require.NotNil(t, stored.Mode, "数据库内陈旧 mode 仍在（列表投影不得改写库）")
	require.Equal(t, domain.PriceModeImage, *stored.Mode)

	rec = do(http.MethodGet, gpoListPath(gid), "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var list GroupPriceOverrideListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Rows, 2)
	byModel := make(map[string]GroupPriceOverride, len(list.Rows))
	for _, row := range list.Rows {
		byModel[row.Model] = row
	}
	require.Nil(t, byModel["gpo-mode-base"].Mode,
		"列表用单次快照的 entries 投影：基底存在 ⇒ Mode=null（不得 N+1 查库）")
	require.NotNil(t, byModel["gpo-mode-other"].Mode, "自立价模型保留 mode")

	// 写库归一：PUT（基底存在、带 mode，且值非法）→ ④a 归一：不报错、响应 Mode=null、
	// 库内 mode NULL（handler 不校验 enum，service 只在基底缺失时判 mode；基底存在时
	// 传任何值都被忽略）。
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-mode-base"),
		`{"mode":"text","rules":[{"seq":1,"set_input_per_m":8}]}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var replaced GroupPriceOverride
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &replaced))
	require.Nil(t, replaced.Mode, "基底存在 ⇒ 回写归一 mode=null 并在响应投影")
	stored, err = fs.GetGroupPriceOverride(context.Background(), gid, "gpo-mode-base")
	require.NoError(t, err)
	require.Nil(t, stored.Mode, "④a：基底存在时写库归一 mode=NULL")
}

// TestGroupPriceOverrideGroupNotFound 组不存在/软删 → 4 端点全 404。
func TestGroupPriceOverrideGroupNotFound(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	now := time.Now()
	dead := int64(4242)
	fs.groups[dead] = &domain.Group{ID: dead, Name: "gpo-dead", DeletedAt: &now}
	for _, gid := range []int64{9999, dead} {
		rec := do(http.MethodGet, gpoListPath(gid), "")
		require.Equal(t, 404, rec.Code, "list gid=%d body=%s", gid, rec.Body.String())
		rec = do(http.MethodGet, gpoEntryPath(gid, "m"), "")
		require.Equal(t, 404, rec.Code, "get gid=%d", gid)
		rec = do(http.MethodPut, gpoEntryPath(gid, "m"),
			`{"mode":"token","rules":[{"seq":1,"set_input_per_m":1,"set_output_per_m":2}]}`)
		require.Equal(t, 404, rec.Code, "put gid=%d", gid)
		rec = do(http.MethodDelete, gpoEntryPath(gid, "m"), "")
		require.Equal(t, 404, rec.Code, "delete gid=%d", gid)
	}
	// 路由参数绑定失败（非整数 id）→ 400 契约信封。
	rec := do(http.MethodGet, "/api/admin/groups/abc/prices", "")
	require.Equal(t, 400, rec.Code)
	var envelope struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
	require.NotEmpty(t, envelope.Error)
}

// TestGroupPriceOverrideStoreErrorIsInternal 审 M1：fake 注入 repo 普通错误 ⇒
// handler 走 WriteServiceErr default → 500 固定文案 "internal error"，且不泄露
// 内部错误文本/细节（列表、单查、PUT 三条读存储路径）。
func TestGroupPriceOverrideStoreErrorIsInternal(t *testing.T) {
	fs, _, do := newGroupPriceAPI(t)
	gid := gpoCreateGroup(t, fs, "gpo-500")
	internalErr := errors.New("pq: relation group_price_overrides exploded at host db-7")

	// 列表：PricingStore 普通错误 → 500。
	fs.groupPriceStoreErr = internalErr
	rec := do(http.MethodGet, gpoListPath(gid), "")
	require.Equal(t, 500, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"internal error"}`, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "exploded")
	require.NotContains(t, rec.Body.String(), "db-7")

	// 单查：同一注入 → 500。
	rec = do(http.MethodGet, gpoEntryPath(gid, "m"), "")
	require.Equal(t, 500, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"internal error"}`, rec.Body.String())

	// PUT：写面 ④ GetPriceEntry 普通错误 → 500（不得吞成 400/404）。
	fs.groupPriceStoreErr = nil
	fs.priceEntryErr = internalErr
	rec = do(http.MethodPut, gpoEntryPath(gid, "gpo-500-model"),
		`{"mode":"token","rules":[{"seq":1,"set_input_per_m":1,"set_output_per_m":2}]}`)
	require.Equal(t, 500, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"internal error"}`, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "exploded")

	// 错误未写入：库内无残留。
	fs.priceEntryErr = nil
	storedList, err := fs.ListGroupPriceOverrides(context.Background(), gid)
	require.NoError(t, err)
	require.Empty(t, storedList)
}
