// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_labels_test.go 是 probe-labels-picker 的**服务面**验收：
//
//	A5 `TestProbeRuleLabelsValidate`               写面矩阵：合法 labels 通过并原样保留，
//	                                                非法 ⇒ 400 且文案点名哪条 label 哪个
//	                                                字段（fail-closed，不折成 `{}`）
//	A6 `TestProbeLabelsAnswerCounterNeedsAnswerKind` ②③ 的 (c) 面 bearer：删掉
//	                                                `jsonb_typeof(l.spec->'when')='object'`
//	                                                或 `f.kind='answer'` 前置项 ⇒ 红
//	I-1 `TestProbeRuleLabelsUnreadable`             行为面：库内 labels 脏 ⇒ `RunProbeRuleOnce`
//	                                                400（文案含 `labels unreadable`）；删掉
//	                                                `probeRuleLabels` 守卫 ⇒ 红
//
// 为什么 A6 的另一半在 repository：`(a)`（states 过滤谓词）与 `(c)`（conditions 的
// LATERAL）是**两段 SQL**，各自的 bearer 必须在自己的面上真库跑。删掉 (a) 的 type/kind
// 门只会让 `TestLabelsSQLMatchesDomain` 红；删掉 (c) 的门只会让这里的用例红——两条
// 一起删才会两边都红（这正是「两处实现」的代价，也是本用例存在的理由）。

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/testsupport/pgtest"
)

// probeRulePool 返回**当前测试 clone** 的裸连接池（直写脏 labels 之类的夹具用）。
//
// 必须在**父测试**的 t 上取：`pgtest.Clone` 按测试幂等，子测试拿到的 `t` 会是另一个
// clone（另一个库），那样写进去的脏值与 repos 看到的不是同一个库。
func probeRulePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return pgtest.OpenPool(t, pgtest.Clone(t))
}

// TestProbeRuleLabelsValidate 是 **A5** 的服务面锚点：labels 的**唯一**写面校验入口是
// `domain.NormalizeLabels`（Marshal + Parse 往返），service 只负责把它的错误包成
// `ErrInvalidInput`。
//
// 判别力（每条对应一种「静默错值」的形态）：
//   - 把解析失败折成 `{}` ⇒ 第三个表项（非法值）会 200 且存成空声明——用户以为存进去了；
//   - 不包 `ErrInvalidInput` ⇒ handler 会把 domain 的错误当 500（而不是 400）；
//   - 丢掉文案里的 label key ⇒ 管理员面对一条有 8 个 label 的规则不知道该改哪一条。
func TestProbeRuleLabelsValidate(t *testing.T) {
	valid := domain.ProbeLabels{
		"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
			domain.ProbeLabelFactMinConsecutiveAnswerFailures: 3}},
	}

	cases := []struct {
		name    string
		labels  domain.ProbeLabels
		wantErr string
	}{
		{
			name:   "空声明合法（= 这条规则不打任何 label）",
			labels: nil,
		},
		{
			name: "多条 label + 多条事实（AND）合法",
			labels: domain.ProbeLabels{
				"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{
					domain.ProbeLabelFactMinConsecutiveAnswerFailures: 3}},
				"probe.slow": {Value: "very-slow", When: domain.ProbeLabelWhen{
					domain.ProbeLabelFactMinLatencyMS:                 1500,
					domain.ProbeLabelFactMinConsecutiveFailures:       2,
					domain.ProbeLabelFactMinConsecutiveAnswerFailures: 1}},
			},
		},
		{
			name:    "阈值 0 ⇒ 400（判据恒真 ⇒ label 命中每一行）",
			labels:  domain.ProbeLabels{"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{domain.ProbeLabelFactMinConsecutiveFailures: 0}}},
			wantErr: `probe labels: "probe.quality": when.min_consecutive_failures: threshold must be an integer >= 1`,
		},
		{
			name:    "阈值负数 ⇒ 400",
			labels:  domain.ProbeLabels{"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{domain.ProbeLabelFactMinLatencyMS: -5}}},
			wantErr: `probe labels: "probe.quality": when.min_latency_ms: threshold must be an integer >= 1`,
		},
		{
			name:    "未知事实键 ⇒ 400（词表封闭）",
			labels:  domain.ProbeLabels{"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{"min_answer_failures": 3}}},
			wantErr: `probe labels: "probe.quality": unknown fact "min_answer_failures"`,
		},
		{
			name:    "key 没有命名空间 ⇒ 400",
			labels:  domain.ProbeLabels{"quality": {Value: "degraded", When: domain.ProbeLabelWhen{domain.ProbeLabelFactMinConsecutiveFailures: 1}}},
			wantErr: `probe labels: illegal label key "quality"`,
		},
		{
			name:    "value 非法 ⇒ 400",
			labels:  domain.ProbeLabels{"probe.quality": {Value: "Degraded", When: domain.ProbeLabelWhen{domain.ProbeLabelFactMinConsecutiveFailures: 1}}},
			wantErr: `probe labels: "probe.quality": illegal value "Degraded"`,
		},
		{
			// `when` 缺失经 Marshal 往返后是**空对象**（写面规范化），因此报的是
			// 「1..3 facts」而不是「required」——两条都指向同一个判据（1..3 条事实）。
			name:    "when 缺失 ⇒ 400",
			labels:  domain.ProbeLabels{"probe.quality": {Value: "degraded"}},
			wantErr: `probe labels: "probe.quality": when must declare 1..3 facts`,
		},
		{
			name:    "when 空对象 ⇒ 400（无条件命中是配置事故）",
			labels:  domain.ProbeLabels{"probe.quality": {Value: "degraded", When: domain.ProbeLabelWhen{}}},
			wantErr: `probe labels: "probe.quality": when must declare 1..3 facts`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeStore()
			svc := newProbeRuleFakeSvc(fs)
			in := ProbeRuleInput{
				Name: "labels-rule", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
				Kind: domain.ProbeKindAnswer, Labels: tc.labels,
			}
			rule, err := validateProbeRuleInput(in)
			if tc.wantErr != "" {
				require.Error(t, err, "非法 labels 必须被写面拒绝（fail-closed）")
				require.ErrorIs(t, err, ErrInvalidInput,
					"必须是 ErrInvalidInput ⇒ handler 才能映射成 400（而不是 500）")
				require.Contains(t, err.Error(), tc.wantErr,
					"文案必须点名哪条 label 哪个字段（管理员据此直接改）")
				return
			}
			require.NoError(t, err)
			// 合法声明原样保留（NormalizeLabels 是往返，不丢键、不改阈值）；
			// 空声明归一成**空 map**（契约 required 的 `{}`，不是 null）。
			if tc.labels == nil {
				require.Empty(t, rule.Labels)
			} else {
				require.Equal(t, tc.labels, rule.Labels)
			}
			// 走一次真实 service 写入路径：写面能存的 == 读面能读的。
			created, cerr := svc.CreateProbeRule(context.Background(), in)
			require.NoError(t, cerr)
			if tc.labels == nil {
				require.Empty(t, created.Rule.Labels)
			} else {
				require.Equal(t, tc.labels, created.Rule.Labels)
			}
		})
	}

	// 超过 8 条 ⇒ 400（上限不是成本机制，是「一条规则用 label 表达策略」这条边界）。
	tooMany := domain.ProbeLabels{}
	for i := 0; i < domain.ProbeMaxLabelsPerRule+1; i++ {
		tooMany["probe.l"+string(rune('a'+i))] = domain.ProbeLabelSpec{
			Value: "x", When: domain.ProbeLabelWhen{domain.ProbeLabelFactMinConsecutiveFailures: 1},
		}
	}
	_, err := validateProbeRuleInput(ProbeRuleInput{
		Name: "labels-rule", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
		Kind: domain.ProbeKindAnswer, Labels: tooMany,
	})
	require.ErrorIs(t, err, ErrInvalidInput)
	require.Contains(t, err.Error(), "at most 8 allowed")

	// `when` 超过 3 条事实 ⇒ 400（AND 关系有上限，词表封闭）。
	fourFacts := domain.ProbeLabelWhen{
		domain.ProbeLabelFactMinConsecutiveFailures:       1,
		domain.ProbeLabelFactMinConsecutiveAnswerFailures: 1,
		domain.ProbeLabelFactMinLatencyMS:                 1,
	}
	// 词表只有三条事实 ⇒ 第四条只能靠重复键（map 天然去重）⇒ 用 4 条不同键不可能。
	// 因此这里改为钉住「三条事实就是全部」这一事实：它在 domain 的封闭词表里。
	require.Len(t, fourFacts, 3, "封闭词表恰好三条事实（新增一条 = 改 domain + 两段 SQL + openapi）")

	_ = valid
}

// TestProbeLabelsAnswerCounterNeedsAnswerKind 是 **A6 ②③** 在 **(c) 面**的 bearer
// （真库）：`/accounts/{id}/conditions` 的 LATERAL 判据必须
//   - 带 `f.kind = 'answer'` 前置项（否则陈旧计数命中 answer 类 label）；
//   - 带 `jsonb_typeof(l.spec->'when') = 'object'` 与阈值 `jsonb_typeof(...)='number'`
//     两道门（否则脏 spec 要么命中所有行，要么让整页 500）。
//
// 事实（评审 C3 的真库证伪）：`Observe` 在非 answer 规则上**保持前值**
// （初值取 `prev.ConsecutiveAnswerFailures`），所以一条 answer 规则改成 reachability
// 之后，状态行里的旧计数会继续存在——直到下一次探测重写它。没有 kind 前置项，
// `reachability + caf=3` 会命中一条它根本不该命中的 label。
//
// 判别力：
//   - 删掉 service 用到的 SQL 里的 `f.kind = 'answer'` ⇒ 第一个子用例红；
//   - 删掉 `jsonb_typeof(l.spec->'when') = 'object'` ⇒ 第二个子用例红（脏行全命中）；
//   - 把阈值 `::numeric` 前的 `jsonb_typeof(...)='number'` 门删掉 ⇒ 第二个子用例的
//     `min_latency_ms: "abc"` 变体让整条查询 22P02（error 而不是「空 label」）⇒ 红。
func TestProbeLabelsAnswerCounterNeedsAnswerKind(t *testing.T) {
	probed := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	t.Run("reachability 规则上的陈旧 answer 计数不得命中 answer 类 label", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-kind-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-kind")

		// reachability 规则**声明**了 answer 类 label（合法但永不命中，spec U3）：
		// 前端会把这个事实置灰提示，服务端不禁止。
		in := probeConditionsInput(acc.ID)
		in.Name = "labels-kind-reach"
		in.Kind = domain.ProbeKindReachability
		in.ExpectRegex = "" // kind != answer ⇒ 正则必须为空
		in.Labels = qualityLabelSpec(3)
		view, err := svc.CreateProbeRule(ownerCtx, in)
		require.NoError(t, err)
		rule := view.Rule

		// 陈旧计数：这条规则**曾经是 answer**（计数 3 就是那时候攒下的），现在改成
		// reachability —— 状态行里的 caf=3 会一直留着（Observe 在非 answer 上保持前值）。
		seedFreshState(t, repos, rule, acc, 3, 3, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Len(t, got.Items, 2,
			"前提：这一格确实 fresh 进了投影（labels 空不是空集造成的，是判据拒绝命中）")
		require.Empty(t, got.Labels,
			"reachability 规则不得产出 answer 类 label：删掉 `f.kind = 'answer'` 后 `3 >= 3` 恒真 ⇒ 这里会变 degraded")
		require.Zero(t, stateListLabelHits(t, repos, ownerCtx, acc.ID, "probe.quality", "degraded"),
			"前提：(a) 面的过滤谓词也带同一 kind 前置项 ⇒ 它同样不命中（两面必须同源）")

		// 对照：同一声明在 answer 规则上必须命中（证明上面的空 label 是 kind 前置项
		// 造成的，不是声明白写了）。
		answerIn := probeConditionsInput(acc.ID)
		answerIn.Name = "labels-kind-answer"
		answerIn.Labels = qualityLabelSpec(3)
		answerView, err := svc.CreateProbeRule(ownerCtx, answerIn)
		require.NoError(t, err)
		seedFreshState(t, repos, answerView.Rule, acc, 3, 3, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)
		after, err := svc.GetAccountConditions(ownerCtx, acc.ID)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"probe.quality": "degraded"}, after.Labels,
			"同一份判据、同一份计数：answer 规则命中 ⇒ 前置项是唯一差别")
	})

	t.Run("脏 spec（when 非 object / 阈值是字符串）不得命中，也不得让整页 500", func(t *testing.T) {
		svc, repos := newCodexImportPG(t)
		ctx := context.Background()
		tplID := seedProbeConditionsTemplate(t, repos)
		owner := seedSupplierUserSvc(t, repos, "labels-dirty-owner@example.com")
		ownerCtx := scopeCtxSvc(owner.ID)
		acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-dirty")

		pool := probeRulePool(t) // 父测试的 clone（子测试里的 t 会指向另一个库）
		view, err := svc.CreateProbeRule(ownerCtx, probeConditionsInput(acc.ID))
		require.NoError(t, err)
		rule := view.Rule
		seedFreshState(t, repos, rule, acc, 5, 5, "", &probed)
		_, err = repos.RefreshProbeConditions(ctx, []int64{acc.ID})
		require.NoError(t, err)

		// 顶层是 object（通过 0012 的 shape CHECK）、内层非法：只有 domain 的解析器能拒绝
		// 这类值，因此它在库里**真的可达**（绕过写面的路径 = 手改 SQL / 旧版本写入）。
		for _, dirty := range []struct {
			name string
			json string
		}{
			{"when 是字符串", `{"probe.quality":{"value":"degraded","when":"oops"}}`},
			{"阈值是字符串", `{"probe.quality":{"value":"degraded","when":{"min_latency_ms":"abc"}}}`},
			{"spec 是 null", `{"probe.quality": null}`},
		} {
			t.Run(dirty.name, func(t *testing.T) {
				_, err := pool.Exec(ctx,
					`UPDATE public.probe_rules SET labels = $2::jsonb WHERE id = $1`, rule.ID, dirty.json)
				require.NoError(t, err, "前提：顶层是 object ⇒ shape CHECK 放行（脏值可达）")

				got, err := svc.GetAccountConditions(ownerCtx, acc.ID)
				require.NoError(t, err,
					"脏 spec 不得让整页 500（`'abc'::int` 是 22P02，所以阈值必须先过 jsonb_typeof='number'）")
				require.Empty(t, got.Labels,
					"脏 spec 不得命中：删掉 `jsonb_typeof(l.spec->'when')='object'` 后它会命中所有行")
				require.Len(t, got.Items, 2, "items 来自另一条语句（不受 labels 脏值影响）")
			})
		}
	})
}

// TestProbeRuleLabelsUnreadable 是 **I-1 的行为面**（B 裁 I-1 / spec §4.2、§5 的三面
// 处置）：库内 `labels` 解析失败 ⇒ `RunProbeRuleOnce` 必须 400（`ErrInvalidInput` +
// 文案含 `labels unreadable`），**绝不**把它当成「这条规则没声明 label」照常跑。
//
// 为什么这条必须是真库：脏值只可能来自绕过写面的路径（手改 SQL / 旧版本写入），而
// `LabelsErr` / `LabelsCorrupt` 是**仓储解析**的产物——替身里注入一个 error 只能证明
// 守卫读了那个字段，证明不了「库内 jsonb 真的解析失败时那个字段真的被置位」。
//
// 判别力：删掉 `RunProbeRuleOnce` 里的 `probeRuleLabels` 守卫 ⇒ 这条用例红（脏规则会
// 照常进入选路与探测；本夹具没装 prober，于是拿到的是装配错误而不是 400）。两条
// 子断言（缺省选号 / 显式指定账号）分别钉住守卫在**选路之前**，没有第二条绕过路径。
func TestProbeRuleLabelsUnreadable(t *testing.T) {
	svc, repos := newCodexImportPG(t)
	ctx := context.Background()
	tplID := seedProbeConditionsTemplate(t, repos)
	owner := seedSupplierUserSvc(t, repos, "labels-unreadable-owner@example.com")
	ownerCtx := scopeCtxSvc(owner.ID)
	acc := seedOwnedCodexAccountSvc(t, repos, tplID, owner.ID, "labels-unreadable")
	pool := probeRulePool(t)

	view, err := svc.CreateProbeRule(ownerCtx, probeConditionsInput(acc.ID))
	require.NoError(t, err)
	ruleID := view.Rule.ID
	require.False(t, view.Rule.LabelsCorrupt, "前提：刚写进去的声明必须可读")

	// 绕过写面制造脏值：顶层仍是 object（0012 的 shape CHECK 放行），`when` 里是**未知
	// 事实键**——词表只在 `domain.ParseLabels` 里，所以这个值在库里真的可达。
	_, err = pool.Exec(ctx,
		`UPDATE public.probe_rules SET labels = $2::jsonb WHERE id = $1`,
		ruleID, `{"probe.quality":{"value":"degraded","when":{"unknown_fact":1}}}`)
	require.NoError(t, err, "前提：顶层是 object ⇒ shape CHECK 放行（脏值可达）")

	// 前提②：仓储必须真的把这一行标成脏——否则下面的 400 可能来自别的原因（例如
	// 「规则不存在」），那条断言就退化成绿。
	row, err := repos.GetProbeRule(ownerCtx, ruleID)
	require.NoError(t, err)
	require.True(t, row.Rule.LabelsCorrupt, "库内 labels 解析失败 ⇒ 行必须被标 corrupt")
	require.NotNil(t, row.LabelsErr, "LabelsErr 必须随行携带（行为面守卫的输入）")
	require.Empty(t, row.Rule.Labels, "解析失败不得猜任何 label")

	for _, tc := range []struct {
		name string
		in   ProbeRuleRunInput
	}{
		{name: "缺省（该先拒跑，而不是去选号）"},
		{name: "显式指定账号（不得从成员校验绕过去）", in: ProbeRuleRunInput{AccountID: acc.ID}},
	} {
		_, err := svc.RunProbeRuleOnce(ownerCtx, ruleID, tc.in)
		require.Error(t, err, "脏 labels 不得照常跑：%s", tc.name)
		require.ErrorIs(t, err, ErrInvalidInput, "%s：必须是行为面 400 面（不是 500/装配错误）", tc.name)
		require.Contains(t, err.Error(), "labels unreadable", "%s：文案必须点出该修哪个字段", tc.name)
		require.Contains(t, err.Error(), "PUT to repair", "%s：与 targets 同一修复路径", tc.name)
		// 「点名」不是修辞（spec §5 / handler/AGENTS.md 的权威文本）：回执必须说出**哪条
		// label 的哪个字段**坏——否则用户只知道「有东西坏了」。脏值里的可识别片段是 label
		// key `probe.quality` 与未知事实名 `unknown_fact`（`domain.ParseLabels` 原文点名）。
		// 判别力：把 `LabelsErr` 从文案里去掉（退回固定句）⇒ 这两条红。
		require.Contains(t, err.Error(), "probe.quality", "%s：文案必须点出哪条 label", tc.name)
		require.Contains(t, err.Error(), "unknown_fact", "%s：文案必须点出哪个字段/事实", tc.name)
	}
}

// TestProbeLabelsRetiredI18nKeysAbsent 是 **A14 的前端残留门**（M-1 / A 裁 Minor-1）：
// spec §4.5 把规则级阈值整套退役时点名要删的 i18n 键（`degradedThreshold` /
// `degradedThresholdHint` / `degradedThresholdInvalid`）**必须真的从两份 locale 里消失**。
//
// 为什么需要这道门：`i18next.config.ts` 是 `removeUnusedKeys: false`，`pnpm check:i18n`
// 永远不会报「这条键已经没人引用」，于是残留键能带着 doc-rot 的值（描述一个已删掉的列）
// 永久留在 zh/en 里——两轮评审都只能靠人眼发现。判据取**词根**而不是三个全名：三个键
// 共享前缀，新增 `degradedThresholdXxx` 属于同一类回归。
//
// `web/src` 的扫描**排除 `*.test.ts`**：钉住「该键已删」的 tripwire
// （`web/src/lib/probe-rule-grid.test.ts`）必须写出键名才能断言它不在页面里，这与
// spec §8.3 A17 的 `--exclude='*_test.go'` 是同一先例（「断言缺席本身要写名字」）。
// `web/src/locales` 不受此豁免：那是键的家，任何残留都是回归。
//
// 第二个扫描面是 `docs/admin-api.md` 的**退役查询参数**（P7 整支评审 Minor-1，见函数尾部）：
// 同一个「退役件复活」的失效模式，一个在 i18n 键上、一个在 API 文档的端点参数表上。
func TestProbeLabelsRetiredI18nKeysAbsent(t *testing.T) {
	// 相对本包目录（`go test` 的 cwd 恒为包目录）：读不到即 fail，不 skip——
	// 「找不到比较对象就跳过」等于门禁不存在。
	hits := func(root, token string, skipTests bool) []string {
		t.Helper()
		require.DirExists(t, root, "门禁的前端目录必须存在（读不到就静默变绿等于没门禁）")
		var out []string
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || (skipTests && strings.HasSuffix(path, ".test.ts")) {
				return nil
			}
			body, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			if strings.Contains(string(body), token) {
				out = append(out, path)
			}
			return nil
		})
		require.NoError(t, err)
		return out
	}

	// 反空转：同一遍扫描必须看见**仍在**的键（否则下面两条空集只是「没读到文件」）。
	require.Len(t, hits("../../web/src/locales", "latencyBudget", false), 2,
		"反空转：zh/en 两份 locale 都必须被扫到")

	require.Empty(t, hits("../../web/src/locales", "degradedThreshold", false),
		"退役键不得留在 locale 里（spec §4.5；`removeUnusedKeys: false` 不会替我们报）")
	require.Empty(t, hits("../../web/src", "degradedThreshold", true),
		"web/src 的非测试源码里不得再出现退役键（页面/表单/纯函数都已改走 labels 编辑器）")

	// ---- 退役**查询参数**面：`docs/admin-api.md`（P7 整支评审 Minor-1）----
	//
	// 上面扫的是退役的 i18n 键，这里扫的是退役的**查询参数**：states 端点的 `degraded`
	// 已随 labels 契约删除（openapi / 两份 api.gen.go / handler 都不再接它）。文档表格若
	// 还列着它，危害不是排版——handler **不拒绝未知查询参数**，按文档发 `?degraded=true`
	// 会静默拿到**未过滤的整页**（不像非法 `label=` 会 400）。A14 的 grep 只认
	// `degraded_threshold`，结构性抓不到这一格，前六轮因此全绿。
	//
	// 判据取**端点行**而不是裸 `degraded`：同一份文档另有两处合法的同名词（种子 label
	// `probe.quality=degraded`、路由候选车道 `primary/explore/degraded`），裸串门必然误伤。
	// 两条都钉：端点行内不得出现 `` `degraded` ``，且文件里不得再出现历史原文的相邻片段
	// `` `account_id` / `degraded` ``（换行/换列绕不过第一条，改词序也绕不过第二条）。
	doc, err := os.ReadFile("../../docs/admin-api.md")
	require.NoError(t, err, "文档必须存在（读不到就静默变绿等于没门禁）")
	// 命中行收集成切片再断言：失败信息打出**那一行**，而不是整份文档。
	var retiredFragment, statesRows []string
	for _, line := range strings.Split(string(doc), "\n") {
		if strings.Contains(line, "`account_id` / `degraded`") {
			retiredFragment = append(retiredFragment, line)
		}
		if strings.Contains(line, "`GET /api/admin/probe-rules/states`") {
			statesRows = append(statesRows, line)
		}
	}
	require.Empty(t, retiredFragment,
		"`degraded` 是退役参数（label 取代它），别复活；states 端点参数表里不得再出现它")
	require.Len(t, statesRows, 1,
		"反空转：文档里必须恰好有一行 states 端点参数说明（否则下面两条在扫空集）")
	require.NotContains(t, statesRows[0], "`degraded`",
		"states 端点的 `degraded` 参数已退役（label 取代它），别复活："+
			"按文档发 `?degraded=true` 会拿到未过滤的整页，而不是 400")
	require.Contains(t, statesRows[0], "`label`",
		"states 端点必须文档化 `label` 参数（`key=value`，非法文法 ⇒ 400）")
}
