// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// probe_rule_threshold_pg_test.go 是 `degraded_threshold` 的**端到端**锚点（真实 PG，
// 真 service，真 repository）：HTTP body → 投影 → 校验/缺省 → 落库 → 读面投影。
//
// 为什么非要有它（P6 评审 I1）：C1/C2 两个 Critical 都是「字段生成了、契约绿了、字段
// 在搬运层丢了」——`go generate` 零漂移与 `grep degraded_threshold api.gen.go` 结构上
// 看不见这种丢失，只有「发一个非默认值、再从库里和读面读回来」能看见。全绿门禁 +
// 功能不可用并存，缺的就是这一格。
//
// 钉的四件事（每一条都在修复前确定性红）：
//
//	① POST 显式 5 ⇒ 响应是 5（旧实现：probeRuleInputFrom 不搬 ⇒ 服务层缺省成 3）；
//	② POST 之后 DB 行也是 5（证明不是只有回执好看——写面投影断链会让库里也是 3）；
//	③ GET 再读回 5（旧实现：probeRuleView 不投影 ⇒ 出参恒 0，契约必填却恒假值）；
//	④ PUT **不带**该键 ⇒ 按 §4.3 缺省回 3 且落库 3（指针三态的缺省路径必须仍然生效，
//	   否则「补字段」就会把 0 当成显式值撞上 0010 的 1..100 CHECK）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// thresholdRuleBody 渲染写面 body（`degradedThreshold` 为 nil 时**省略键**，即 PUT 的
// 「什么都没改」形态；否则发出显式整数）。
func thresholdRuleBody(name string, degradedThreshold *int) string {
	body := map[string]any{
		"name":   name,
		"model":  "m1",
		"prompt": "answer 21",
		"kind":   "answer",
		// 明确选中平台作用域下的全部账号：本条用例只关心阈值搬运，目标集不该是变量。
		"enabled": true,
	}
	if degradedThreshold != nil {
		body["degraded_threshold"] = *degradedThreshold
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func TestProbeRuleDegradedThresholdRoundTrip(t *testing.T) {
	repos, pool := probePGBase(t)
	ctx := context.Background()
	api := New(probePGService(t, repos, &probeStub{}))

	createReq := func() *http.Request {
		five := 5
		return httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules",
			strings.NewReader(thresholdRuleBody("threshold-roundtrip", &five)))
	}

	// ① POST 显式 5：响应必须是 5（不是服务层缺省的 3）。
	rec := httptest.NewRecorder()
	api.PostProbeRules(rec, createReq())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created ProbeRule
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.Equal(t, 5, created.DegradedThreshold,
		"POST 回执的 degraded_threshold 必须是请求里的 5（probeRuleInputFrom 漏搬 ⇒ 3；probeRuleView 漏投影 ⇒ 0）")
	require.NotZero(t, created.Id)

	// ② 库里也是 5：端到端，而不是「回执投影自己编了个数」。
	var stored int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT degraded_threshold FROM probe_rules WHERE id = $1`, created.Id).Scan(&stored))
	require.Equal(t, 5, stored, "落库行必须是 5（写面投影断链时这里是 3）")

	// ③ GET 再读回 5：读面投影不能丢字段。
	readRec := httptest.NewRecorder()
	api.GetProbeRulesId(readRec, httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/x", http.NoBody), created.Id)
	require.Equal(t, http.StatusOK, readRec.Code, readRec.Body.String())
	var readBack ProbeRule
	require.NoError(t, json.Unmarshal(readRec.Body.Bytes(), &readBack))
	require.Equal(t, 5, readBack.DegradedThreshold,
		"GET 的 degraded_threshold 必须是 5（probeRuleView 漏投影 ⇒ 恒 0）")

	// ④ PUT **不带**该键 ⇒ §4.3 的缺省路径仍然生效：answer 规则缺省回 3，且落库 3。
	putRec := httptest.NewRecorder()
	api.PatchProbeRulesId(putRec, httptest.NewRequest(http.MethodPut, "/api/admin/probe-rules/x",
		strings.NewReader(thresholdRuleBody("threshold-roundtrip", nil))), created.Id)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
	var updated ProbeRule
	require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &updated))
	require.Equal(t, 3, updated.DegradedThreshold, "缺键 ⇒ answer 规则缺省 3（domain.ProbeDefaultDegradedThreshold）")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT degraded_threshold FROM probe_rules WHERE id = $1`, created.Id).Scan(&stored))
	require.Equal(t, 3, stored, "缺键 ⇒ 落库也是 3")

	// 筛选/列表也走同一个投影（GetProbeRules 的 items 与单条不得分叉）。
	listRec := httptest.NewRecorder()
	api.GetProbeRules(listRec, httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules", http.NoBody))
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var list ProbeRuleListResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	require.Equal(t, 3, list.Items[0].DegradedThreshold, "列表投影与单条投影必须同源")

	// 非 answer 规则：显式 0 是**合法取值**而不是缺失（缺省路径只在 answer 上生效）。
	reachBody := `{"name":"threshold-reachability","model":"m1","prompt":"ping","kind":"reachability","enabled":true}`
	reachRec := httptest.NewRecorder()
	api.PostProbeRules(reachRec, httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules",
		strings.NewReader(reachBody)))
	require.Equal(t, http.StatusOK, reachRec.Code, reachRec.Body.String())
	var reach ProbeRule
	require.NoError(t, json.Unmarshal(reachRec.Body.Bytes(), &reach))
	require.Zero(t, reach.DegradedThreshold,
		"非 answer 规则的阈值恒 0（0010 的双向 CHECK）；缺省值不得覆盖成 3")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT degraded_threshold FROM probe_rules WHERE id = $1`, reach.Id).Scan(&stored))
	require.Zero(t, stored, "非 answer 规则落库 0（依赖列 DEFAULT 3 会撞 23514）")
	// 清理：把两条规则删掉（`probePGBase` 每个用例一个 clone，这里只是让收尾与仓库
	// 「删规则 = 纯委托 + 返回历史命中集」的签名一致；命中集为空）。
	_, err := repos.DeleteProbeRule(ctx, created.Id)
	require.NoError(t, err)
	_, err = repos.DeleteProbeRule(ctx, reach.Id)
	require.NoError(t, err)
}
