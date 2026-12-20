// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// probe_rule_labels_pg_test.go 是 `labels` 的**端到端**锚点（真实 PG，真 service，
// 真 repository）：HTTP body → 投影 → 校验 → 落库 → 读面投影。
//
// 它接棒退役的 `probe_rule_threshold_pg_test.go`（那条钉的 `degraded_threshold` 列已随
// 0013 物理删除）。同一套判别力被搬到 labels 上：**一个字段生成了、契约绿了、在搬运层
// 丢了**——`go generate` 零漂移与 `grep json:"labels" api.gen.go` 结构上看不见这种丢失，
// 只有「发一个非默认值、再从库里和读面读回来」能看见。
//
// 钉的四件事（每一条都在修复前确定性红）：
//
//	① POST 显式声明（非种子 key + `min_consecutive_failures: 2`）⇒ 回执原样；
//	② POST 之后 DB 行也是同样的 jsonb（证明不是只有回执好看）；
//	③ GET / 列表再读回同一份声明（两个投影函数必须同源）；
//	④ PUT **不带** `labels` ⇒ `{}`（服务端**不种子**：缺省就是没有 label）。
//
// 另有 A5 的脏值面：`labels` 顶层是 object、内层非法时读面必须给出
// `labels_corrupt=true` + `labels={}`（行为面 400 见 service 的 TestProbeRuleLabelsValidate）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler/supplier"
)

func TestProbeRuleGridRoutes(t *testing.T) {
	repos, pool := probePGBase(t)
	api := New(probePGService(t, repos, &probeStub{}))
	admin := Handler(api)
	sup := supplier.Handler(supplierSurface{api: api})
	ctx := context.Background()
	tpl := probePGTemplate(t, repos)
	owner := probePGUser(t, repos, "first@example.org").ID
	other := probePGUser(t, repos, "second@example.org").ID
	a := probePGAccount(t, repos, tpl.ID, owner, "mine")
	b := probePGAccount(t, repos, tpl.ID, other, "other")
	rule := func(uid int64, name string) domain.ProbeRule {
		t.Helper()
		r, err := repos.ProbeRules.CreateProbeRule(domain.WithAccountScope(ctx, domain.SupplierAccountScope(uid)), domainRuleForLabels(0, name))
		require.NoError(t, err)
		return r
	}
	first, second, foreign := rule(owner, "first"), rule(owner, "second"), rule(other, "foreign")
	at := time.Date(2026, 8, 9, 10, 0, 0, 0, time.UTC)
	for _, cell := range []domain.ProbeRuleState{
		{RuleID: first.ID, AccountID: a.ID, AssertionStatus: "false", ConsecutiveAnswerFailures: 3},
		{RuleID: second.ID, AccountID: a.ID, AssertionStatus: "true", RuleRevision: 42},
		{RuleID: foreign.ID, AccountID: a.ID, ErrorClass: "timeout"},
		{RuleID: first.ID, AccountID: b.ID, ErrorClass: "timeout"},
		{RuleID: foreign.ID, AccountID: b.ID, AssertionStatus: "true"},
	} {
		cell.ProbedAt, cell.NextDueAt, cell.ObservedAt = &at, at, at
		cell.IdentityRevision, cell.RuleRevision = 1, max(cell.RuleRevision, 1)
		require.NoError(t, repos.ProbeRuleStates.SaveState(ctx, cell))
	}
	get := func(uid int64, query string, want int) (int, []map[string]any) {
		t.Helper()
		router, path, scope := admin, "", domain.PlatformAccountScope()
		if uid != 0 {
			router, path, scope = sup, SupplierSurfaceBaseURL, domain.SupplierAccountScope(uid)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(domain.WithAccountScope(ctx, scope), http.MethodGet, path+"/probe-rules/states?"+query, nil)
		router.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, query)
		var body struct {
			Total int
			Items []map[string]any
		}
		if want == http.StatusOK {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.NotNil(t, body.Items)
		}
		return body.Total, body.Items
	}
	for _, query := range []string{"grid=", "grid=invalid", "grid=all&rule_id=0", "grid=current&account_id=1", "grid=issues&label=probe.quality%3Ddegraded", "grid=all&limit=0", "grid=all&limit=-1", "grid=history&offset=-1"} {
		get(0, query, http.StatusBadRequest)
		get(owner, query, http.StatusBadRequest)
	}
	total, cells := get(owner, "grid=issues&limit=1&owner_uid=0", http.StatusOK)
	require.Equal(t, 1, total)
	require.Len(t, cells, 2)
	require.Equal(t, "mine", cells[0]["account_name"])
	require.Equal(t, "first", cells[0]["rule_name"])
	require.Equal(t, "active", cells[0]["account_status"])
	require.Equal(t, false, cells[0]["historical"])
	require.Equal(t, map[string]any{"probe.quality": "degraded"}, cells[0]["labels"])
	require.Equal(t, "second", cells[1]["rule_name"])
	require.Equal(t, true, cells[1]["historical"])
	total, cells = get(owner, "grid=all&limit=1&offset=1", http.StatusOK)
	require.Equal(t, 1, total)
	require.Empty(t, cells)
	total, cells = get(other, "grid=issues", http.StatusOK)
	require.Zero(t, total)
	require.Empty(t, cells)
	total, cells = get(0, "grid=all", http.StatusOK)
	require.Equal(t, 2, total)
	require.Len(t, cells, 5)
	// Without grid, only rule ownership applies and a limit can still split an account.
	total, cells = get(owner, "limit=1&offset=1", http.StatusOK)
	require.Equal(t, 3, total)
	require.Len(t, cells, 1)
	require.Equal(t, "other", cells[0]["account_name"])
	require.NotContains(t, cells[0], "historical")
	require.NotContains(t, cells[0], "account_status")

	_, err := pool.Exec(ctx, `WITH extra AS (
		INSERT INTO accounts (name, template_id, upstream_key, created_at, updated_at)
		SELECT 'extra-' || n, $1, '', $2, $2 FROM generate_series(1, 101) n RETURNING id
	) INSERT INTO probe_rule_state (rule_id, account_id, identity_revision, rule_revision, next_due_at, observed_at)
	  SELECT $3, id, 1, 1, $2, $2 FROM extra`, tpl.ID, at, first.ID)
	require.NoError(t, err)
	// Two probed accounts come first and carry three extra sibling cells.
	for query, n := range map[string]int{"": 100, "grid=current": 23, "grid=all&limit=500": 103} {
		_, cells := get(0, query, http.StatusOK)
		require.Len(t, cells, n, query)
	}
}

// labelsRuleBody 渲染写面 body（`labels` 为 nil 时**省略键**，即 PUT 的「什么都没改」
// 形态；否则发出显式对象）。
func labelsRuleBody(name string, labels map[string]any) string {
	body := map[string]any{
		"name":   name,
		"model":  "m1",
		"prompt": "answer 21",
		"kind":   "answer",
		// 本条用例只关心 labels 搬运，目标集不该是变量。
		"enabled": true,
	}
	if labels != nil {
		body["labels"] = labels
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func TestProbeRuleLabelsRoundTrip(t *testing.T) {
	repos, pool := probePGBase(t)
	ctx := context.Background()
	api := New(probePGService(t, repos, &probeStub{}))

	// 非默认声明：**不是**种子 key（证明 label 是数据而不是某个硬编码的「降智」），
	// 且判据用另一个事实（min_consecutive_failures），阈值 2。
	declared := map[string]any{
		"probe.cost": map[string]any{
			"value": "expensive",
			"when":  map[string]any{"min_consecutive_failures": 2},
		},
	}

	// ① POST：回执必须原样带回声明（漏搬 ⇒ `{}`，而 `{}` 在契约里是合法值 ⇒ 静默错值）。
	rec := httptest.NewRecorder()
	api.PostProbeRules(rec, httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules",
		strings.NewReader(labelsRuleBody("labels-roundtrip", declared))))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created ProbeRule
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotZero(t, created.Id)
	require.Equal(t, "expensive", created.Labels["probe.cost"].Value,
		"POST 回执必须原样带回声明的 label（probeRuleInputFrom 漏搬 ⇒ `{}`；probeRuleView 漏投影 ⇒ `{}`）")
	require.Equal(t, 2, created.Labels["probe.cost"].When["min_consecutive_failures"])
	require.False(t, created.LabelsCorrupt, "刚写进去的声明必须可读")

	// ② 库里也是同一份 jsonb：端到端，而不是「回执投影自己编了个值」。
	var stored string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT labels::text FROM probe_rules WHERE id = $1`, created.Id).Scan(&stored))
	require.JSONEq(t,
		`{"probe.cost":{"value":"expensive","when":{"min_consecutive_failures":2}}}`, stored,
		"落库行必须是同一份声明（写面投影断链时这里是 `{}`）")

	// ③ GET / 列表读回：两个投影函数必须同源（单条漏投影时列表仍绿的情况真实发生过）。
	readRec := httptest.NewRecorder()
	api.GetProbeRulesId(readRec, httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules/x", http.NoBody), created.Id)
	require.Equal(t, http.StatusOK, readRec.Code, readRec.Body.String())
	var readBack ProbeRule
	require.NoError(t, json.Unmarshal(readRec.Body.Bytes(), &readBack))
	require.Equal(t, "expensive", readBack.Labels["probe.cost"].Value,
		"GET 必须读回声明的 label（probeRuleView 漏投影 ⇒ `{}`）")

	listRec := httptest.NewRecorder()
	api.GetProbeRules(listRec, httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules", http.NoBody))
	require.Equal(t, http.StatusOK, listRec.Code, listRec.Body.String())
	var list ProbeRuleListResponse
	require.NoError(t, json.Unmarshal(listRec.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	require.Equal(t, readBack.Labels, list.Items[0].Labels, "列表投影与单条投影必须同源")

	// ④ PUT **不带** `labels` ⇒ `{}`（服务端**不种子**：缺省就是没有 label）。
	// 注意这是 PUT 全量替换语义：省略键 = 清空声明，与「新建 answer 规则默认带种子」
	// （前端表单初值，§4.5）是两件事。
	putRec := httptest.NewRecorder()
	api.PatchProbeRulesId(putRec, httptest.NewRequest(http.MethodPut, "/api/admin/probe-rules/x",
		strings.NewReader(labelsRuleBody("labels-roundtrip", nil))), created.Id)
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
	var updated ProbeRule
	require.NoError(t, json.Unmarshal(putRec.Body.Bytes(), &updated))
	require.Empty(t, updated.Labels, "缺键 ⇒ 空声明（服务端不得塞任何种子 label）")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT labels::text FROM probe_rules WHERE id = $1`, created.Id).Scan(&stored))
	require.JSONEq(t, `{}`, stored, "缺键 ⇒ 落库 `{}`（不是 null：0012 的 shape CHECK 会拒 null）")

	// 非法 labels ⇒ 400（不是 500）：写面的判据在 domain.ParseLabels，错误必须映射成 400。
	for _, bad := range []struct{ name, body string }{
		{"未知事实键", `{"probe.cost":{"value":"expensive","when":{"min_spend":1}}}`},
		{"阈值 0", `{"probe.cost":{"value":"expensive","when":{"min_consecutive_failures":0}}}`},
		{"key 无命名空间", `{"cost":{"value":"expensive","when":{"min_consecutive_failures":1}}}`},
		{"value 非法", `{"probe.cost":{"value":"Expensive","when":{"min_consecutive_failures":1}}}`},
	} {
		t.Run(bad.name+" ⇒ 400", func(t *testing.T) {
			badRec := httptest.NewRecorder()
			body := `{"name":"labels-bad","model":"m1","prompt":"p","kind":"answer","enabled":true,` +
				`"labels":` + bad.body + `}`
			api.PostProbeRules(badRec, httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules",
				strings.NewReader(body)))
			require.Equal(t, http.StatusBadRequest, badRec.Code, badRec.Body.String())
			require.Contains(t, badRec.Body.String(), "invalid input",
				"必须是 400 面的固定信封（domain 的错误经 ErrInvalidInput 映射）")
		})
	}

	// 清理：删掉规则（`probePGBase` 每个用例一个 clone）。
	_, err := repos.DeleteProbeRule(ctx, created.Id)
	require.NoError(t, err)
}

// TestProbeRuleLabelsCorrupt 是 **A5 的展示面**：库内 labels 解析失败时
// `labels={}` + `labels_corrupt=true`（不是 500，也不是「静默当成没有 label」）。
//
// 为什么这条必须是 handler 层：`labels_corrupt` 是**契约字段**，它的搬运（以及
// 「与 targets_corrupt 是两个独立位」）只在这一层看得见。数据层的同一判据由
// repository 的 TestProbeRuleLabelsCorruptRow 钉住。
//
// 判别力：
//   - 把 `LabelsCorrupt: rule.LabelsCorrupt` 删掉 ⇒ 第一个子用例红（前端会以为这条
//     规则只是没声明 label）；
//   - 让 labels 与 targets 共用一个 corrupt 位 ⇒ 第二个子用例红（运维读到混成因的数字）。
func TestProbeRuleLabelsCorrupt(t *testing.T) {
	api, store, _ := newProbeTestHandler(t, &probeStub{})
	healthy := domainRuleForLabels(1, "labels-ok")
	dirty := domainRuleForLabels(2, "labels-dirty")
	store.mu.Lock()
	store.probeRules = []domain.ProbeRule{healthy, dirty}
	store.probeRulesByID = map[int64]domain.ProbeRule{1: healthy, 2: dirty}
	store.probeRuleLabelsCorrupt = map[int64]bool{2: true}
	store.probeRuleCorrupt = map[int64]bool{3: true} // 另一个脏值位（不在本列表里）
	store.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/probe-rules", http.NoBody)
	api.GetProbeRules(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body ProbeRuleListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Items, 2)

	byID := map[int64]ProbeRule{}
	for _, item := range body.Items {
		byID[item.Id] = item
	}
	require.False(t, byID[1].LabelsCorrupt, "可读的规则不得被标 corrupt")
	require.Equal(t, "degraded", byID[1].Labels["probe.quality"].Value,
		"可读的规则必须原样带回声明")

	require.True(t, byID[2].LabelsCorrupt, "库内 labels 解析失败 ⇒ 展示面必须置位 labels_corrupt")
	require.Empty(t, byID[2].Labels, "解析失败 ⇒ 空 map（不猜任何值）")
	require.False(t, byID[2].TargetsCorrupt,
		"labels 脏值不得污染 targets_corrupt（两个独立位：成因与处置都不同）")
}

// domainRuleForLabels 造一条声明了种子 label 的规则（handler 面夹具）。
func domainRuleForLabels(id int64, name string) domain.ProbeRule {
	return domain.ProbeRule{
		ID: id, OwnerUID: 0, Name: name, Model: "m1", Prompt: "p",
		Kind: domain.ProbeKindAnswer, Labels: qualityLabelDecl(3),
		IntervalS: 60, Enabled: true, Revision: 1,
	}
}

// TestProbeRuleRunRejectsLabelsUnreadable 是 **I-1 的 HTTP 面**：库内 `labels` 解析失败
// ⇒ `POST /probe-rules/{id}/run` 必须 400 且文案含 `labels unreadable`（与 `targets`
// 同一处置）。这条是「三处权威文本都说 400、代码真得有 400」的唯一端到端证据：
//
//   - `internal/handler/AGENTS.md` 的「行为面（保存/测试）400」；
//   - `openapi/openapi.yaml` 的 `labels_corrupt` 描述（⇒ `api.gen.go` 的同段注释）；
//   - `CHANGELOG.md` 的 `refuses to run (400)`。
//
// 判别力：删掉 service 的 `probeRuleLabels` 守卫 ⇒ 这条红（脏规则照常进入选路；本夹具
// 的模板下没有账号 ⇒ 回 200 `skipped=true`，而不是 400）。脏值由**直接 UPDATE** 制造：
// 顶层 object 能过 0012 的 shape CHECK，只有 `domain.ParseLabels` 认识词表。
func TestProbeRuleRunRejectsLabelsUnreadable(t *testing.T) {
	repos, pool := probePGBase(t)
	ctx := domain.WithAccountScope(context.Background(), domain.PlatformAccountScope())
	api := New(probePGService(t, repos, &probeStub{}))

	rule, err := repos.ProbeRules.CreateProbeRule(ctx, domain.ProbeRule{
		Name: "labels-unreadable-run", Model: "m1", Prompt: "answer 21",
		Format: domain.FormatOpenAIChat, Kind: domain.ProbeKindAnswer,
		Labels: qualityLabelDecl(3), IntervalS: 60, Enabled: true,
	})
	require.NoError(t, err)
	require.False(t, rule.LabelsCorrupt, "前提：刚写进去的声明必须可读")

	_, err = pool.Exec(ctx,
		`UPDATE public.probe_rules SET labels = $2::jsonb WHERE id = $1`,
		rule.ID, `{"probe.quality":{"value":"degraded","when":{"unknown_fact":1}}}`)
	require.NoError(t, err, "前提：顶层是 object ⇒ shape CHECK 放行（脏值可达）")

	rec := httptest.NewRecorder()
	api.PostProbeRulesIdRun(rec,
		httptest.NewRequest(http.MethodPost, "/api/admin/probe-rules/x/run", http.NoBody), rule.ID)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "labels unreadable",
		"400 文案必须点出该修哪个字段（前端据此区分「没声明」与「读不懂」）")
	require.Contains(t, rec.Body.String(), "PUT to repair", "修复路径与 targets 同一句")
	// 「点名哪条 label 哪个字段」是两面权威文本（`internal/handler/AGENTS.md` 与 spec §5）
	// 对**测试面**的承诺，不是只对保存面：回执必须带仓储解析错误的原文——脏值里的
	// label key 与未知事实名都要能读到。判别力：service 把 `LabelsErr` 从文案里去掉
	// ⇒ 这两条红（status 仍是 400，所以只有它们能发现「文案退化成固定句」）。
	require.Contains(t, rec.Body.String(), "probe.quality", "400 文案必须点名坏在哪条 label")
	require.Contains(t, rec.Body.String(), "unknown_fact", "400 文案必须点名坏在哪个字段/事实")
}
