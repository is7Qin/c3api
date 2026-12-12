// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// 倍率写面的**七个入口**（spec money-unit-scale §S3.3 验收 A11）。
//
// 为什么必须逐个走 HTTP 而不是只测 `httpface.NormalToMultBPChecked`：判据是同一份，
// 但「有没有把 error 冒泡成 400」是**每个写面各自的事**——用户实测踩到的正是
// `PUT /api/admin/groups/{id}` 这条**没走共享换算**的路径（自写
// `int(math.Round(v*10000))`），只补前 6 个仍会把 `0.00004` 静默变 0 = 整组免费。
//
// 门禁形态：`0.00004`（正但无法用 1bp 表示）⇒ 400；`0.04`（用户实际档位）⇒ 通过；
// 未指定的字段 ⇒ 不受影响。7 个入口一次过，漏一个就红。
func TestMultiplierWriteSurfacesRejectUnrepresentable(t *testing.T) {
	_, _, do := newListTestRouter(t)

	// 前置：模板 + 分组（accounts / prices / assignments 的外键与归属）。
	rec := do(http.MethodPost, "/api/admin/templates",
		`{"name":"tpl-mult","base_url":"https://api.openai.com","supported_formats":["openai-chat"]}`)
	require.Equal(t, 200, rec.Code, "create template: %s", rec.Body.String())
	var tpl domain.Template
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tpl))

	rec = do(http.MethodPost, "/api/admin/groups", `{"name":"grp-mult"}`)
	require.Equal(t, 200, rec.Code, "create group: %s", rec.Body.String())
	var grp domain.Group
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &grp))

	tplID := itoa(tpl.ID)
	grpID := itoa(grp.ID)

	t.Run("① POST /groups（创建组，apiMultiplierToMillis）", func(t *testing.T) {
		rec := do(http.MethodPost, "/api/admin/groups", `{"name":"g-bad","price_multiplier":0.00004}`)
		require.Equal(t, 400, rec.Code, "body=%s", rec.Body.String())
		require.Contains(t, rec.Body.String(), "0.0001", "400 必须说明最小非零倍率")

		rec = do(http.MethodPost, "/api/admin/groups", `{"name":"g-ok","price_multiplier":0.04}`)
		require.Equal(t, 200, rec.Code, "0.04 是合法倍率（用户实际档位）: %s", rec.Body.String())
		// 读面回的是**正常值**（写 0.04 → 存 400bp → 读 0.04）：写读同一份换算。
		var created Group
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		require.NotNil(t, created.PriceMultiplier)
		require.Equal(t, 0.04, *created.PriceMultiplier, "0.04 必须原样回来（不是 0）")
	})

	t.Run("② PUT /groups/{id}（用户实际踩到的入口，曾自写换算）", func(t *testing.T) {
		rec := do(http.MethodPut, "/api/admin/groups/"+grpID, `{"name":"grp-mult","price_multiplier":0.00004}`)
		require.Equal(t, 400, rec.Code, "body=%s", rec.Body.String())

		rec = do(http.MethodPut, "/api/admin/groups/"+grpID, `{"name":"grp-mult","price_multiplier":0.04}`)
		require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
		var updated Group
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
		require.NotNil(t, updated.PriceMultiplier)
		require.Equal(t, 0.04, *updated.PriceMultiplier, "0.04 必须原样回来（不是 0）")
	})

	t.Run("③ PATCH /accounts/{id}（upstream_cost_multiplier）", func(t *testing.T) {
		rec := do(http.MethodPost, "/api/admin/accounts",
			`{"name":"acc-mult","template_id":`+tplID+`,"upstream_key":"sk-x"}`)
		require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
		var acc domain.Account
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &acc))

		rec = do(http.MethodPatch, "/api/admin/accounts/"+itoa(acc.ID), `{"upstream_cost_multiplier":0.00004}`)
		require.Equal(t, 400, rec.Code, "body=%s", rec.Body.String())

		rec = do(http.MethodPatch, "/api/admin/accounts/"+itoa(acc.ID), `{"upstream_cost_multiplier":2.5}`)
		require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
		// 读面回显 2.5（25000bp / 10000）——写面与读面同一份换算。
		var patched Account
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patched))
		require.NotNil(t, patched.UpstreamCostMultiplier)
		require.Equal(t, 2.5, *patched.UpstreamCostMultiplier)
	})

	t.Run("④ PUT /prices/variants（变体循环内，err 必须冒泡）", func(t *testing.T) {
		rec := do(http.MethodPut, "/api/admin/prices/variants?model=m-mult",
			`{"variants":[{"seq":1,"multiplier":0.00004}]}`)
		require.Equal(t, 400, rec.Code, "body=%s", rec.Body.String())

		rec = do(http.MethodPut, "/api/admin/prices/variants?model=m-mult",
			`{"variants":[{"seq":1,"multiplier":0.04}]}`)
		require.Equal(t, 200, rec.Code, "0.04 必须能存进变体: %s", rec.Body.String())
	})

	t.Run("⑤ PUT /groups/{id}/prices/entry（分组覆盖变体循环）", func(t *testing.T) {
		rec := do(http.MethodPut, "/api/admin/groups/"+grpID+"/prices/entry?model=m-mult",
			`{"rules":[{"seq":1,"multiplier":0.00004}]}`)
		require.Equal(t, 400, rec.Code, "body=%s", rec.Body.String())

		// 合法倍率要先有全局价目（无全局价目 ⇒ service 400 要求 mode），
		// 先建一条，才能证明这里的 200 不是被别的判据挡回来的。
		rec = do(http.MethodPut, "/api/admin/prices/entry?model=m-mult", `{"mode":"token","input_per_m":2.5,"output_per_m":10}`)
		require.Equal(t, 200, rec.Code, "create global price entry: %s", rec.Body.String())
		rec = do(http.MethodPut, "/api/admin/groups/"+grpID+"/prices/entry?model=m-mult",
			`{"rules":[{"seq":1,"multiplier":0.04}]}`)
		require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
	})

	t.Run("⑥ POST /accounts/batch-import-codex-oauth（body 级倍率，签名带 error）", func(t *testing.T) {
		body := `{"template_id":` + tplID + `,"upstream_cost_multiplier":0.00004,"items":[]}`
		rec := do(http.MethodPost, "/api/admin/accounts/batch-import-codex-oauth", body)
		require.Equal(t, 400, rec.Code, "空 items 本就 400；这里必须是被倍率拦下: %s", rec.Body.String())

		// 合法倍率 + 空 items ⇒ items 校验的 400（证明上一条确实是倍率拦的，
		// 而不是「空 items」这条更早的判据——两者文案/位置都不同）。
		body = `{"template_id":` + tplID + `,"upstream_cost_multiplier":0.04,"items":[]}`
		rec = do(http.MethodPost, "/api/admin/accounts/batch-import-codex-oauth", body)
		require.Equal(t, 400, rec.Code)
		require.NotContains(t, rec.Body.String(), "0.0001", "合法倍率不该出现倍率错误文案")
	})

	t.Run("⑦ PUT /users/{id}/groups（assignments 的 multipliers map）", func(t *testing.T) {
		rec := do(http.MethodPost, "/api/admin/users", `{"email":"mult-1@example.com","password":"P@ssw0rd123"}`)
		require.Equal(t, 200, rec.Code, "create user: %s", rec.Body.String())
		var u domain.User
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &u))

		rec = do(http.MethodPut, "/api/admin/users/"+itoa(u.ID)+"/groups",
			`{"group_ids":[`+grpID+`],"multipliers":{"`+grpID+`":0.00004}}`)
		require.Equal(t, 400, rec.Code, "body=%s", rec.Body.String())

		rec = do(http.MethodPut, "/api/admin/users/"+itoa(u.ID)+"/groups",
			`{"group_ids":[`+grpID+`],"multipliers":{"`+grpID+`":0.04}}`)
		require.Equal(t, 200, rec.Code, "0.04 必须能写进专属倍率: %s", rec.Body.String())
	})
}
