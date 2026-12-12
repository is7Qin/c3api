// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/auth"
	"github.com/is7qin/c3api/internal/domain"
	userapi "github.com/is7qin/c3api/internal/handler/user"
	"github.com/is7qin/c3api/internal/service"
)

// catalogSched 模型目录注入的 Scheduler 面：运行时视图（service.RuntimeProvider）
// + 组可路由模型能力（service.RouteModelsProvider，经 s.sched 能力探测取出）。
type catalogSched interface {
	service.RuntimeProvider
	service.RouteModelsProvider
}

// routeSched 实现上述两面：组可路由模型集合（快照缺失/组失效 → ok=false）。
// 嵌入 fakeSched 提供运行时视图桩——模型目录对 s.sched 做能力探测，无独立装配参数。
type routeSched struct {
	fakeSched
	byGroup map[int64][]string
}

func (f routeSched) GroupModels(groupID int64) ([]string, bool) {
	models, ok := f.byGroup[groupID]
	return models, ok
}

// newModelCatalogRouters 双路由（admin 建组 + user 面）；route（组可路由模型面）
// 经 Deps.Scheduler 注入。用户专属倍率走 Store 的 group_assignment（既有依赖，
// 无额外注入参数）。route 的 map 为引用类型——可在建组拿到 id 后回填。
func newModelCatalogRouters(t *testing.T, route catalogSched) (
	doAdmin, doUser func(method, path, body, token string) *httptest.ResponseRecorder,
	store *fakeStore, svc *service.Service,
) {
	t.Helper()
	store = newFakeStore()
	svc = service.New(service.Deps{
		Store: store, Scheduler: route,
		Invalidate: service.NopInvalidator{}, Auth: &fakeKeys{}, EmailCodeStore: store,
	})

	adminH := New(svc)
	ar := chi.NewRouter()
	ar.Mount("/", adminH.Router())

	iss := auth.NewIssuer("test-secret")
	ur := userapi.Router(svc, iss, fakeUserStatus{store: store}, nil, nil, userapi.Features{})

	do := func(h http.Handler) func(string, string, string, string) *httptest.ResponseRecorder {
		return func(method, path, body, token string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			} else {
				req.Header.Set("Authorization", "Bearer admin-tok")
			}
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}
	}
	return do(ar), do(ur), store, svc
}

// createGroup 管理面建组（body 为 JSON；支持 price_multiplier 组默认倍率），返回组 id。
func createGroup(t *testing.T, doAdmin func(string, string, string, string) *httptest.ResponseRecorder, body string) int64 {
	t.Helper()
	rec := doAdmin(http.MethodPost, "/api/admin/groups", body, "")
	require.Equal(t, http.StatusOK, rec.Code, "create %s: %s", body, rec.Body.String())
	var g Group
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &g))
	return *g.ID
}

// grantOverride 给该用户在该组设专属倍率覆盖（万分数）——走 Store 的 assignment
// 表（与生产同一数据源：专属覆盖填充 group_assignments.price_multiplier）。
func grantOverride(t *testing.T, store *fakeStore, groupID, userID int64, mult int) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.GrantGroup(ctx, groupID, userID))
	require.NoError(t, store.SetAssignmentMultiplier(ctx, groupID, userID, &mult))
}

// TestUserModelsWiring A2/A3/A4：模型原样透出、倍率为快照值（毫分 → USD）、变体随
// 模型返回（Seq 升序）；有效倍率 = 专属覆盖 ?? 组默认；无价模型 Mode=null + 价格全
// null；同一模型跨组重复不去重。
func TestUserModelsWiring(t *testing.T) {
	routeByGroup := map[int64][]string{}
	doAdmin, doUser, store, svc := newModelCatalogRouters(t, routeSched{byGroup: routeByGroup})

	g1 := createGroup(t, doAdmin, `{"name":"g1"}`)
	g2 := createGroup(t, doAdmin, `{"name":"g2"}`)

	ctx := context.Background()
	// 价格快照：token 模型（含缓存列 + 变体），另有无价模型（快照异源）。
	_, err := store.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{
			Model: "m-token", Mode: domain.PriceModeToken,
			InputPerM: new(int64(2_500_000_000)), OutputPerM: new(int64(10_000_000_000)),
			CacheReadPerM: new(int64(250_000_000)), CacheWritePerM: new(int64(1_250_000_000)),
			Provider: new("openai"), SupportsPromptCaching: new(true), Source: domain.PricingSourceLitellm,
		},
	})
	require.NoError(t, err)
	// 故意乱序写入：断言返回按 Seq 升序。
	_, err = store.ReplacePriceVariants(ctx, "m-token", []*domain.PriceVariant{
		{Model: "m-token", Seq: 2, CtxMin: new(int64(128000)), MultBP: new(int(15000))},
		{Model: "m-token", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(3_000_000_000))},
	})
	require.NoError(t, err)
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	routeByGroup[g1] = []string{"m-token", "m-noprice"}
	routeByGroup[g2] = []string{"m-token"}

	token, uid := registerAndGet(t, doUser, "models@example.com")
	grantOverride(t, store, g1, uid, 20000) // g1 专属覆盖 ×2；g2 无覆盖 → 组默认 ×1

	rec := doUser(http.MethodGet, "/api/user/models", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "models: %s", rec.Body.String())
	var got []userapi.CatalogGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got, 2)

	byName := map[string]userapi.CatalogGroup{}
	for _, g := range got {
		byName[*g.Group.Name] = g
	}

	// 有效倍率：专属覆盖 ×2 / 无覆盖默认 ×1。
	require.Equal(t, 2.0, *byName["g1"].Group.EffectiveMultiplier, "专属覆盖优先")
	require.Equal(t, 1.0, *byName["g2"].Group.EffectiveMultiplier, "无覆盖 → 组默认")

	modelByName := func(g userapi.CatalogGroup, name string) userapi.CatalogModel {
		for _, m := range g.Models {
			if m.Model == name {
				return m
			}
		}
		t.Fatalf("model %q not found in group %v", name, *g.Group.Name)
		return userapi.CatalogModel{}
	}

	// token 模型：价格单位 → USD；Provider/SupportsPromptCaching 透出；变体升序。
	mt := modelByName(byName["g1"], "m-token")
	require.Equal(t, "token", *mt.Mode)
	require.Equal(t, 2.5, *mt.InputPerM)
	require.Equal(t, 10.0, *mt.OutputPerM)
	require.Equal(t, 0.25, *mt.CacheReadPerM)
	require.Equal(t, 1.25, *mt.CacheWritePerM)
	require.Equal(t, "openai", *mt.Provider)
	require.True(t, *mt.SupportsPromptCaching)
	require.Len(t, mt.Variants, 2)
	require.Equal(t, 1, mt.Variants[0].Seq)
	require.Equal(t, "priority", *mt.Variants[0].ServiceTier)
	require.Equal(t, 3.0, *mt.Variants[0].SetInputPerM)
	require.Equal(t, 2, mt.Variants[1].Seq)
	require.Equal(t, 1.5, *mt.Variants[1].Multiplier)
	require.Equal(t, int64(128000), *mt.Variants[1].CtxMin)

	// 无价模型：Mode=null + 价格字段全 null + 无变体。
	mn := modelByName(byName["g1"], "m-noprice")
	require.Nil(t, mn.Mode)
	require.Nil(t, mn.InputPerM)
	require.Nil(t, mn.OutputPerM)
	require.Nil(t, mn.PricePerImage)
	require.Empty(t, mn.Variants)

	// 同一模型跨组重复不去重：g2 亦有 m-token，价同。
	require.Equal(t, 2.5, *modelByName(byName["g2"], "m-token").InputPerM)
}

// TestUserModelsProviderNotInjected 降级：Scheduler 不提供组模型能力（未装配）→
// 组 Models=[]（不整页报错）；有效倍率回落组默认。
func TestUserModelsProviderNotInjected(t *testing.T) {
	doAdmin, doUser, _, _ := newModelCatalogRouters(t, nil)
	createGroup(t, doAdmin, `{"name":"g1"}`)
	token, _ := registerAndGet(t, doUser, "degraded@example.com")

	rec := doUser(http.MethodGet, "/api/user/models", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "models: %s", rec.Body.String())
	var got []userapi.CatalogGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got, 1)
	require.Empty(t, got[0].Models, "无组模型能力 → 该组空模型")
	require.Equal(t, 1.0, *got[0].Group.EffectiveMultiplier, "无覆盖 → 组默认 ×1")
}

// TestUserModelsEffectiveMultiplier 有效倍率 = 专属覆盖 ?? 组默认：无覆盖取组默认
// （含 ≠×1 的情形），覆盖存在则覆盖优先。
func TestUserModelsEffectiveMultiplier(t *testing.T) {
	doAdmin, doUser, store, _ := newModelCatalogRouters(t, routeSched{byGroup: map[int64][]string{}})
	gid := createGroup(t, doAdmin, `{"name":"g15","price_multiplier":1.5}`)
	token, uid := registerAndGet(t, doUser, "gdef@example.com")

	effective := func() float64 {
		rec := doUser(http.MethodGet, "/api/user/models", "", token)
		require.Equal(t, http.StatusOK, rec.Code, "models: %s", rec.Body.String())
		var got []userapi.CatalogGroup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Len(t, got, 1)
		require.NotNil(t, got[0].Group.EffectiveMultiplier)
		return *got[0].Group.EffectiveMultiplier
	}

	require.Equal(t, 1.5, effective(), "无覆盖 → 组默认 ×1.5")

	grantOverride(t, store, gid, uid, 5000) // 专属覆盖 ×0.5
	require.Equal(t, 0.5, effective(), "专属覆盖优先 ×0.5")
}

// TestUserGroupsEffectiveMultiplier A4：/api/user/groups 附加 EffectiveMultiplier
// （专属覆盖 / 无覆盖默认）；既有 Group.PriceMultiplier 语义不变（组默认）。
func TestUserGroupsEffectiveMultiplier(t *testing.T) {
	doAdmin, doUser, store, _ := newModelCatalogRouters(t, nil)
	g1 := createGroup(t, doAdmin, `{"name":"g1","price_multiplier":1.5}`)
	createGroup(t, doAdmin, `{"name":"g2"}`)

	token, uid := registerAndGet(t, doUser, "groups-eff@example.com")
	grantOverride(t, store, g1, uid, 20000) // 覆盖 ×2；g2 无 → 默认 ×1

	rec := doUser(http.MethodGet, "/api/user/groups", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "groups: %s", rec.Body.String())
	var groups []userapi.UserGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &groups))
	require.Len(t, groups, 2)

	byName := map[string]userapi.UserGroup{}
	for _, g := range groups {
		byName[*g.Name] = g
	}
	require.Equal(t, 2.0, *byName["g1"].EffectiveMultiplier, "专属覆盖优先")
	require.Equal(t, 1.0, *byName["g2"].EffectiveMultiplier, "无覆盖 → 组默认")
	require.Equal(t, 1.5, *byName["g1"].PriceMultiplier, "组默认语义不变（与有效倍率非冗余）")
}

// TestUserModelsGroupPriceOverride 用户面按组合成价（spec group-price-override
// §10.1/§10.3）：同一模型跨组显示价可不同（本组覆盖层）／自立价（全局价表无该
// 模型）／无价模型保持 Mode=null；合成价**不乘倍率**（倍率单独透出，计费时施加）；
// 契约字段集合不变、响应无来源/覆盖标注。
func TestUserModelsGroupPriceOverride(t *testing.T) {
	routeByGroup := map[int64][]string{}
	doAdmin, doUser, store, svc := newModelCatalogRouters(t, routeSched{byGroup: routeByGroup})

	g1 := createGroup(t, doAdmin, `{"name":"gpo1","price_multiplier":1.5}`)
	g2 := createGroup(t, doAdmin, `{"name":"gpo2"}`)

	ctx := context.Background()
	// 全局价表：token 模型（含 1 条全局变体）+ 无价模型（快照缺行）。
	_, err := store.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{
			Model: "m-token", Mode: domain.PriceModeToken,
			InputPerM: new(int64(2_500_000_000)), OutputPerM: new(int64(10_000_000_000)),
			Provider: new("openai"), Source: domain.PricingSourceLitellm,
		},
	})
	require.NoError(t, err)
	_, err = store.ReplacePriceVariants(ctx, "m-token", []*domain.PriceVariant{
		{Model: "m-token", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(3_000_000_000))},
	})
	require.NoError(t, err)
	// 孤儿变体模型：有全局 variants、无 price_entries 行（旧实现既有形状：
	// Entry=nil + Variants 透出；用户面 Mode=null 且价格字段全 null）。
	_, err = store.ReplacePriceVariants(ctx, "m-orphan", []*domain.PriceVariant{
		{Model: "m-orphan", Seq: 1, SetInputPerM: new(int64(70_000_000))},
	})
	require.NoError(t, err)

	// 组覆盖夹具（fake 的装载第三路直接读该视图）：
	//   g1：m-token = 条件规则 + 无条件规则（mult 1.5 + set input）；m-standalone = 自立价；
	//   g2：m-token = 不同覆盖价（跨组同模型不同价）。
	store.groupPriceOverrides[g1] = map[string]*domain.GroupPriceOverride{
		"m-token": {GroupID: g1, Model: "m-token", Rules: []*domain.PriceVariant{
			{Model: "m-token", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(1_111_110_000))},
			{Model: "m-token", Seq: 2, MultBP: new(15000), SetInputPerM: new(int64(9_990_000_000))},
		}},
		"m-standalone": {GroupID: g1, Model: "m-standalone", Mode: new(domain.PriceModeToken), Rules: []*domain.PriceVariant{
			{Model: "m-standalone", Seq: 1, ServiceTier: new("priority"), SetInputPerM: new(int64(1_110_000))},
			{Model: "m-standalone", Seq: 2, SetInputPerM: new(int64(5_000_000_000)), SetOutputPerM: new(int64(6_000_000_000))},
		}},
	}
	store.groupPriceOverrides[g2] = map[string]*domain.GroupPriceOverride{
		"m-token": {GroupID: g2, Model: "m-token", Rules: []*domain.PriceVariant{
			{Model: "m-token", Seq: 1, SetInputPerM: new(int64(7_000_000_000))},
		}},
	}
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	routeByGroup[g1] = []string{"m-token", "m-standalone", "m-noprice", "m-orphan"}
	routeByGroup[g2] = []string{"m-token"}

	token, uid := registerAndGet(t, doUser, "models-override@example.com")
	grantOverride(t, store, g1, uid, 20000) // 用户专属倍率 ×2（仅展示，不乘进合成价）

	rec := doUser(http.MethodGet, "/api/user/models", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "models: %s", rec.Body.String())
	// 契约字段集合不变、无来源/覆盖标注（字段语义只经既有 CatalogModel/CatalogVariant）。
	require.NotContains(t, rec.Body.String(), "Override")
	require.NotContains(t, rec.Body.String(), "Source")
	var got []userapi.CatalogGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got, 2)

	byName := map[string]userapi.CatalogGroup{}
	for _, g := range got {
		byName[*g.Group.Name] = g
	}
	modelByName := func(g userapi.CatalogGroup, name string) userapi.CatalogModel {
		for _, m := range g.Models {
			if m.Model == name {
				return m
			}
		}
		t.Fatalf("model %q not found in group %v", name, *g.Group.Name)
		return userapi.CatalogModel{}
	}

	// 组 1：合成价 = 无条件规则（set 优先、mult 取整）；倍率 ×2 只透出、不乘。
	m1 := modelByName(byName["gpo1"], "m-token")
	require.Equal(t, "token", *m1.Mode)
	require.Equal(t, 9.99, *m1.InputPerM, "g1 覆盖价（9.99e9 单位/1M → $9.99），不乘用户 ×2 倍率")
	require.Equal(t, 15.0, *m1.OutputPerM, "全局价 ×覆盖 mult 1.5（1e10 → 1.5e10 单位/1M → $15）")
	require.Nil(t, m1.CacheReadPerM)
	require.Equal(t, "openai", *m1.Provider)
	require.Equal(t, 2.0, *byName["gpo1"].Group.EffectiveMultiplier, "倍率仍单独透出（展示/计费两侧约定不变）")
	// Variants = 本组条件规则 ++ 全局变体（各自 seq 原样，不合并去重）。
	require.Len(t, m1.Variants, 2)
	require.Equal(t, 1, m1.Variants[0].Seq)
	require.InDelta(t, 1.11111, *m1.Variants[0].SetInputPerM, 1e-9, "本组条件规则在前")
	require.Equal(t, 1, m1.Variants[1].Seq)
	require.Equal(t, 3.0, *m1.Variants[1].SetInputPerM, "全局变体在后（seq 序保持）")

	// 组 2：同模型不同覆盖价（不同值、无条件规则 ⇒ Variants 只有全局变体）。
	m2 := modelByName(byName["gpo2"], "m-token")
	require.Equal(t, 7.0, *m2.InputPerM, "g2 自己的覆盖价（7e9 单位/1M → $7）")
	require.Equal(t, 10.0, *m2.OutputPerM, "g2 无 mult ⇒ 输出继承全局价")
	require.NotEqual(t, *m1.InputPerM, *m2.InputPerM, "同模型跨组显示价可不同（本需求）")
	require.Len(t, m2.Variants, 1)
	require.Equal(t, 3.0, *m2.Variants[0].SetInputPerM)

	// 组 1 自立价模型：全局价表无该模型，覆盖 mode=token ⇒ 合成 Entry（否则显示无价）。
	ms := modelByName(byName["gpo1"], "m-standalone")
	require.Equal(t, "token", *ms.Mode)
	require.Equal(t, 5.0, *ms.InputPerM)
	require.Equal(t, 6.0, *ms.OutputPerM)
	require.Nil(t, ms.CacheReadPerM)
	require.Nil(t, ms.Provider)
	require.Len(t, ms.Variants, 1, "自立价：无条件规则并入 Entry，条件规则仍以 Variants 透出")
	require.Equal(t, 1, ms.Variants[0].Seq)

	// 组 1 无价模型：无全局价、无覆盖 ⇒ Mode/价格全 null（既有行为不变）。
	mn := modelByName(byName["gpo1"], "m-noprice")
	require.Nil(t, mn.Mode)
	require.Nil(t, mn.InputPerM)
	require.Nil(t, mn.OutputPerM)
	require.Empty(t, mn.Variants)

	// 组 1 孤儿变体模型：有全局变体、无全局价 ⇒ Mode/价格全 null，变体仍透出
	// （handler 投影既有形状；P4 展示投影保持该形状，code 审 M3 钉子）。
	mo := modelByName(byName["gpo1"], "m-orphan")
	require.Nil(t, mo.Mode)
	require.Nil(t, mo.InputPerM)
	require.Nil(t, mo.OutputPerM)
	require.Nil(t, mo.Provider)
	require.Len(t, mo.Variants, 1)
	require.Equal(t, 1, mo.Variants[0].Seq)
	require.InDelta(t, 0.07, *mo.Variants[0].SetInputPerM, 1e-9)
}

// TestUserModelsExposeCacheWrite1h 是 spec 2026-12-01-cache-ttl-billing §6.1 #33：
// 用户面模型目录透出 1h 缓存写价（毫分 → USD，独立字段 CacheWrite1hPerM）；
// nil（未发布）→ null，0（免费）→ 0；**组覆盖的 mult/set 不作用于 1h**（解析核
// N4 在展示投影上的锁定：覆盖命中后 InputPerM 变、CacheWrite1hPerM 不变）。
func TestUserModelsExposeCacheWrite1h(t *testing.T) {
	routeByGroup := map[int64][]string{}
	doAdmin, doUser, store, svc := newModelCatalogRouters(t, routeSched{byGroup: routeByGroup})

	gid := createGroup(t, doAdmin, `{"name":"ttl1h"}`)
	ctx := context.Background()
	_, err := store.UpsertPriceEntriesFromLiteLLM(ctx, []*domain.PriceEntry{
		{
			Model: "m-ttl-1h", Mode: domain.PriceModeToken,
			InputPerM: new(int64(3_000_000_000)), OutputPerM: new(int64(15_000_000_000)),
			CacheReadPerM: new(int64(300_000_000)), CacheWritePerM: new(int64(3_750_000_000)),
			CacheWrite1hPerM: new(int64(6_000_000_000)), Source: domain.PricingSourceLitellm,
		},
		{
			Model: "m-ttl-unpublished", Mode: domain.PriceModeToken,
			InputPerM: new(int64(1_000_000_000)), OutputPerM: new(int64(4_000_000_000)),
			Source: domain.PricingSourceLitellm,
		},
		{
			Model: "m-ttl-zero", Mode: domain.PriceModeToken,
			InputPerM: new(int64(1_000_000_000)), OutputPerM: new(int64(4_000_000_000)),
			CacheWrite1hPerM: new(int64(0)), Source: domain.PricingSourceLitellm,
		},
	})
	require.NoError(t, err)
	require.NoError(t, svc.ReloadPricingCtx(ctx))

	// 组覆盖：无条件规则 mult 1.5 + set input（只应改 input，不动 1h）。
	store.groupPriceOverrides[gid] = map[string]*domain.GroupPriceOverride{
		"m-ttl-1h": {GroupID: gid, Model: "m-ttl-1h", Rules: []*domain.PriceVariant{
			{Model: "m-ttl-1h", Seq: 1, MultBP: new(15000), SetInputPerM: new(int64(9_990_000_000))},
		}},
	}
	require.NoError(t, svc.ReloadPricingCtx(ctx))
	routeByGroup[gid] = []string{"m-ttl-1h", "m-ttl-unpublished", "m-ttl-zero"}

	token, _ := registerAndGet(t, doUser, "models-ttl1h@example.com")
	rec := doUser(http.MethodGet, "/api/user/models", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "models: %s", rec.Body.String())
	var got []userapi.CatalogGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got, 1)
	byName := map[string]userapi.CatalogModel{}
	for _, m := range got[0].Models {
		byName[m.Model] = m
	}

	m := byName["m-ttl-1h"]
	require.NotNil(t, m.CacheWrite1hPerM, "1h 价必须透出（不是 —）")
	require.Equal(t, 6.0, *m.CacheWrite1hPerM, "6e9 单位/1M → USD/1M")
	require.Equal(t, 9.99, *m.InputPerM, "前提：组覆盖命中并改写 input")
	require.Equal(t, 6.0, *m.CacheWrite1hPerM, "组覆盖 mult/set 不作用于 1h（N4）")
	require.Nil(t, byName["m-ttl-unpublished"].CacheWrite1hPerM, "nil = 未发布 → null（不回退 0）")
	require.NotNil(t, byName["m-ttl-zero"].CacheWrite1hPerM, "显式 0 必须与 null 可判别")
	require.Zero(t, *byName["m-ttl-zero"].CacheWrite1hPerM)
}

// TestUserGroupsOrgGrantsDisplay 语义 A + 展示倍率（X6 / R5 G5）：组织授予的私有组
// 出现在 /api/user/groups，有效倍率取组织候选（domain.EffectiveMultiplier 定序）；
// NULL 倍率 = 授予但不改价 → 回退组默认。此用例在「删掉展示侧 org 候选」时变红。
func TestUserGroupsOrgGrantsDisplay(t *testing.T) {
	doAdmin, doUser, store, _ := newModelCatalogRouters(t, nil)
	createPrivate := func(body string) int64 {
		rec := doAdmin(http.MethodPost, "/api/admin/groups", body, "")
		require.Equal(t, http.StatusOK, rec.Code, "create %s: %s", body, rec.Body.String())
		var g Group
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &g))
		return *g.ID
	}
	gFree := createPrivate(`{"name":"g-org-free","visibility":"private","price_multiplier":1.5}`)
	gKeep := createPrivate(`{"name":"g-org-keep","visibility":"private","price_multiplier":1.5}`)
	token, uid := registerAndGet(t, doUser, "org-display@example.com")

	zero := 0
	if store.orgGrants == nil {
		store.orgGrants = make(map[int64][]*domain.OrgGrantedGroup)
	}
	store.orgGrants[uid] = []*domain.OrgGrantedGroup{
		{GroupID: gFree, PriceMultiplier: &zero}, // 0 = 免费（组织授予优先）
		{GroupID: gKeep},                         // nil = 授予但不改价 → 组默认 1.5
	}

	rec := doUser(http.MethodGet, "/api/user/groups", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "groups: %s", rec.Body.String())
	var groups []userapi.UserGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &groups))
	require.Len(t, groups, 2, "组织授予的私有组对成员可见（语义 A）")
	byName := map[string]userapi.UserGroup{}
	for _, g := range groups {
		byName[*g.Name] = g
	}
	freeGroup, ok := byName["g-org-free"]
	require.True(t, ok, "g-org-free 必须可见")
	require.NotNil(t, freeGroup.EffectiveMultiplier)
	require.Equal(t, 0.0, *freeGroup.EffectiveMultiplier, "组织授予 0 ⇒ 免费（展示面走 org 候选）")
	keepGroup, ok := byName["g-org-keep"]
	require.True(t, ok, "g-org-keep 必须可见（NULL 倍率仍授予可见性）")
	require.NotNil(t, keepGroup.EffectiveMultiplier)
	require.Equal(t, 1.5, *keepGroup.EffectiveMultiplier, "nil = 授予但不改价 ⇒ 回退组默认 ×1.5")
}
