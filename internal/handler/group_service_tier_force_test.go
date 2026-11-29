// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGroupServiceTierForceAPI 管理面强制 service_tier 契约：POST/GET/PUT 往返
// （snake_case 入 / PascalCase 出）、大小写变体折叠、非法形状 400、PUT 三态
// （缺省/null 保持、显式空配置清空）、无配置键省略；用户面 Group 块不得出现该键。
func TestGroupServiceTierForceAPI(t *testing.T) {
	doAdmin, doUser, _ := newSharedRouters(t)

	adminJSON := func(t *testing.T, method, path, body string) (int, string) {
		t.Helper()
		rec := doAdmin(method, path, body, "")
		return rec.Code, rec.Body.String()
	}

	create := func(t *testing.T, body string) (Group, string) {
		t.Helper()
		code, raw := adminJSON(t, http.MethodPost, "/api/admin/groups", body)
		require.Equal(t, http.StatusOK, code, "create %s: %s", body, raw)
		var g Group
		require.NoError(t, json.Unmarshal([]byte(raw), &g))
		return g, raw
	}
	getRaw := func(t *testing.T, id string) string {
		t.Helper()
		code, raw := adminJSON(t, http.MethodGet, "/api/admin/groups/"+id, "")
		require.Equal(t, http.StatusOK, code, "get: %s", raw)
		return raw
	}

	// POST：snake_case 入 → PascalCase 出（原始 JSON 断言键名与值）。
	g, raw := create(t, `{"name":"stf-a","service_tier_force":{"priority":["gpt-6-astra","gpt-6.1-sol"],"ultrafast":["gpt-6.2-sol"]}}`)
	require.NotNil(t, g.ID)
	require.Contains(t, raw, `"ServiceTierForce"`, "admin 读取面是 PascalCase: %s", raw)
	require.NotNil(t, g.ServiceTierForce)
	require.NotNil(t, g.ServiceTierForce.Priority)
	require.Equal(t, []string{"gpt-6-astra", "gpt-6.1-sol"}, *g.ServiceTierForce.Priority)
	require.NotNil(t, g.ServiceTierForce.Ultrafast)
	require.Equal(t, []string{"gpt-6.2-sol"}, *g.ServiceTierForce.Ultrafast)
	require.Nil(t, g.ServiceTierForce.Flex, "未配置档位不得出现")

	// 大小写变体键（编码期折叠）：内层 PascalCase/全大写 → 200 且等价落值。
	gFold, _ := create(t, `{"name":"stf-fold","service_tier_force":{"Priority":["gpt-6-astra"],"ULTRAFAST":["gpt-6.2-sol"],"Flex":["gpt-6-luna"]}}`)
	require.NotNil(t, gFold.ServiceTierForce)
	require.Equal(t, []string{"gpt-6-astra"}, *gFold.ServiceTierForce.Priority)
	require.Equal(t, []string{"gpt-6.2-sol"}, *gFold.ServiceTierForce.Ultrafast)
	require.Equal(t, []string{"gpt-6-luna"}, *gFold.ServiceTierForce.Flex)

	// 非法形状 → 400：非数组 / 未知键 / 元素类型非法 / [null]（空串模型名）。
	for _, body := range []string{
		`{"name":"stf-bad1","service_tier_force":{"priority":"gpt-6-astra"}}`,
		`{"name":"stf-bad2","service_tier_force":{"bogus":["m"]}}`,
		`{"name":"stf-bad3","service_tier_force":{"priority":[123]}}`,
		`{"name":"stf-bad4","service_tier_force":{"priority":[null]}}`,
		`{"name":"stf-bad5","service_tier_force":{"priority":["gpt 6.2"]}}`,
	} {
		code, raw := adminJSON(t, http.MethodPost, "/api/admin/groups", body)
		require.Equal(t, http.StatusBadRequest, code, "非法配置必须 400: %s → %s", body, raw)
	}

	id := itoa64(*g.ID)

	// PUT 缺省 → 保持原值（键仍在）。
	code, raw := adminJSON(t, http.MethodPut, "/api/admin/groups/"+id, `{"name":"stf-a"}`)
	require.Equal(t, http.StatusOK, code, "put omit: %s", raw)
	require.Contains(t, getRaw(t, id), `"ServiceTierForce"`, "PUT 缺省保持原值")

	// PUT 外层 service_tier_force:null → 保持原值。
	code, raw = adminJSON(t, http.MethodPut, "/api/admin/groups/"+id, `{"name":"stf-a","service_tier_force":null}`)
	require.Equal(t, http.StatusOK, code, "put null: %s", raw)
	kept := getRaw(t, id)
	require.Contains(t, kept, `"ServiceTierForce"`, "外层 null 保持原值")

	// PUT {"priority":null} → 全量替换为空（其他档位一并清空）→ GET 键省略。
	code, raw = adminJSON(t, http.MethodPut, "/api/admin/groups/"+id, `{"name":"stf-a","service_tier_force":{"priority":null}}`)
	require.Equal(t, http.StatusOK, code, "put clear: %s", raw)
	require.NotContains(t, getRaw(t, id), `"ServiceTierForce"`, "显式空配置 = 清空")

	// PUT 显式非空 → 全量替换（旧档位消失）。
	code, raw = adminJSON(t, http.MethodPut, "/api/admin/groups/"+id, `{"name":"stf-a","service_tier_force":{"flex":["gpt-6-luna"]}}`)
	require.Equal(t, http.StatusOK, code, "put replace: %s", raw)
	var replaced Group
	require.NoError(t, json.Unmarshal([]byte(getRaw(t, id)), &replaced))
	require.NotNil(t, replaced.ServiceTierForce)
	require.NotNil(t, replaced.ServiceTierForce.Flex)
	require.Equal(t, []string{"gpt-6-luna"}, *replaced.ServiceTierForce.Flex)
	require.Nil(t, replaced.ServiceTierForce.Priority, "旧档位随全量替换消失")

	// 无配置 → admin GET 原始 JSON 省略键。
	gNone, rawNone := create(t, `{"name":"stf-none"}`)
	require.NotNil(t, gNone.ID)
	require.NotContains(t, rawNone, `"ServiceTierForce"`, "无配置键省略: %s", rawNone)

	// 用户面：/api/user/groups 与 /api/user/models 的 Group 块均不得出现该键
	// （UserGroup 生成类型字段存在但 handler 不填充 → omitempty 省略）。
	token, _ := registerAndGet(t, doUser, "stf-user@example.com")
	rec := doUser(http.MethodGet, "/api/user/groups", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "user groups: %s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "ServiceTierForce", "用户面 /api/user/groups 不得泄漏")

	rec = doUser(http.MethodGet, "/api/user/models", "", token)
	require.Equal(t, http.StatusOK, rec.Code, "user models: %s", rec.Body.String())
	require.NotContains(t, rec.Body.String(), "ServiceTierForce", "用户面 /api/user/models 不得泄漏")

	// 原样值保真：带点/斜杠模型名不被过滤/改写。
	gByte, _ := create(t, `{"name":"stf-bytes","service_tier_force":{"ultrafast":["gpt-6.2-sol","org/model.v1"]}}`)
	require.NotNil(t, gByte.ServiceTierForce)
	require.NotNil(t, gByte.ServiceTierForce.Ultrafast)
	require.Equal(t, []string{"gpt-6.2-sol", "org/model.v1"}, *gByte.ServiceTierForce.Ultrafast,
		"元素保真透传（不 trim、不改大小写、不删点/斜杠）")

	// 供应商面只读候选列表复用管理面列表实现，但 service_tier_force 只属管理面
	// （创建/更新/读取）：非管理面响应必须省略该键；管理面同一条数据仍输出。
	supAPI := newTestHandler(t)
	postRec := httptest.NewRecorder()
	supAPI.PostGroups(postRec, httptest.NewRequest(http.MethodPost, "/api/admin/groups",
		strings.NewReader(`{"name":"stf-supplier","service_tier_force":{"priority":["gpt-6-astra"]}}`)))
	require.Equal(t, http.StatusOK, postRec.Code, "seed group: %s", postRec.Body.String())

	adminRec := httptest.NewRecorder()
	supAPI.GetGroups(adminRec, httptest.NewRequest(http.MethodGet, "/api/admin/groups", nil), GetGroupsParams{})
	require.Equal(t, http.StatusOK, adminRec.Code, "admin list: %s", adminRec.Body.String())
	require.Contains(t, adminRec.Body.String(), `"ServiceTierForce"`, "管理面列表输出该字段（对照）")

	supRec := httptest.NewRecorder()
	supAPI.SupplierSurfaceHandler().ServeHTTP(supRec,
		httptest.NewRequest(http.MethodGet, "/api/user/supplier/groups", nil))
	require.Equal(t, http.StatusOK, supRec.Code, "supplier list: %s", supRec.Body.String())
	require.NotContains(t, supRec.Body.String(), "ServiceTierForce",
		"供应商面只读候选列表不得输出仅管理面的 service_tier_force: %s", supRec.Body.String())
}
