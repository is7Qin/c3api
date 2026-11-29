// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_scope_test.go 是 **C1 的锚点**：列表项的有效作用域必须与巡检同源。
//
// 缺陷现场：分组被**软删**后 probe_rules.group_id 仍指着那个 id，而巡检经
// resolveProbeRuleGroupID 把它解析成 nil ⇒ 实际探该 owner 名下**全部**账号。界面
// 当时只按 `group_id == null` 渲染，于是列表写「分组 #N」而实际探全部账号——方向
// 从 I-1 的「漏探」翻成「静默扩大探测范围 + 成本放大」，且永久。
//
// 判据不能落在「前端也判一下分组存活」（那是第二份真相），只能落在「service 给出的
// ScopeEffective 与 worker 用的分组实参一致」。因此本文件的核心断言是**两条路径的
// 对照**：同一条规则，worker 的 DueAndMissing 收到什么分组，列表项就必须报什么作用域。
//
// 变异判别力：把 annotateProbeRuleScope 里的 `probeRuleScopeEffective(groupID)` 换成
// `probeRuleScopeEffective(rule.GroupID)`（即绕过存活解析、直接看列值）⇒「已软删」
// 与「分组缺失」两条子用例红。把整个 annotate 调用删掉 ⇒ ScopeEffective 为空串，
// handler 的保守回退会报 all ⇒ 同样的两条红。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// TestListProbeRulesScopeEffectiveMatchesWorker 是 C1 的正确性锚点。
//
// 每个子用例都同时问两条路径：
//
//	worker：DueAndMissing 实际收到的 groupID（nil = 全部账号）
//	列表：  ListProbeRules 返回的 ScopeEffective（all / group）
//
// 两者必须一致——这正是「列表作用域与巡检同源」的定义。
func TestListProbeRulesScopeEffectiveMatchesWorker(t *testing.T) {
	const (
		ruleID int64 = 7
		liveID int64 = 42
		goneID int64 = 43
		missID int64 = 44
	)
	deletedAt := time.Now()

	for _, tc := range []struct {
		name string
		// groupID 是规则行里的 group_id（存储面：NULL / >0）。
		groupID *int64
		// groups 是库里的分组行（软删的带 DeletedAt）。值型：两个 fake 的 groups
		// 字段类型不同（fakeStore 用指针、fakeProbeRuleStore 用值），测试表只写一份。
		groups map[int64]domain.Group
		// wantScope 是列表必须报的有效作用域。
		wantScope string
		why       string
	}{
		{
			name:      "未绑定分组 ⇒ all",
			groupID:   nil,
			groups:    map[int64]domain.Group{liveID: {ID: liveID}},
			wantScope: domain.ProbeScopeAll,
			why:       "group_id = NULL 本来就是「该 owner 名下全部账号」",
		},
		{
			name:      "绑定存活分组 ⇒ group",
			groupID:   idPtr(liveID),
			groups:    map[int64]domain.Group{liveID: {ID: liveID}},
			wantScope: domain.ProbeScopeGroup,
			why:       "存活分组必须报 group，否则列表会把「只探某组」误报成「探全部」",
		},
		{
			name:      "绑定**已软删**分组 ⇒ all（C1 的缺陷现场）",
			groupID:   idPtr(goneID),
			groups:    map[int64]domain.Group{goneID: {ID: goneID, DeletedAt: &deletedAt}},
			wantScope: domain.ProbeScopeAll,
			why: "软删后巡检探全部账号（resolveProbeRuleGroupID ⇒ nil），" +
				"而 group_id 列仍是那个 id。列表若报 group，就是在说「分组 #N」而实际探全部",
		},
		{
			name:      "绑定已不存在的分组 ⇒ all",
			groupID:   idPtr(missID),
			groups:    map[int64]domain.Group{},
			wantScope: domain.ProbeScopeAll,
			why:       "行已缺失与软删是同一业务事件（「这个分组不再存在」），语义必须一致",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, fs := newProbeRuleSvc(t)
			fs.groups = ptrGroupMap(tc.groups)
			rule := domain.ProbeRule{
				ID: ruleID, Revision: 1, GroupID: tc.groupID,
				Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
			}
			fs.probeRules = []domain.ProbeRule{rule}
			fs.probeRuleByID = map[int64]domain.ProbeRule{ruleID: rule}

			// ① 列表：报什么作用域。
			rules, err := svc.ListProbeRules(context.Background())
			require.NoError(t, err)
			require.Len(t, rules, 1)
			require.Equal(t, tc.wantScope, rules[0].ScopeEffective, tc.why)

			// ② worker：实际收到什么分组。两者必须一致——这就是「同源」的定义。
			w := newProbeRuleWorker(&fakeProbeRuleStore{
				rules:  []domain.ProbeRule{rule},
				lockOK: true,
				due:    []repository.DueRow{dueRow(1, false)},
				groups: tc.groups,
			}, &fakeRuleProber{})
			// worker 用的是它自己的 store 实参；这里只需要 DueAndMissing 收到的分组，
			// 因此复用同一个 fake 并读回 capturedGroup（不能用 fs：它不记录）。
			w.Tick(context.Background())

			wantGroup := (*int64)(nil)
			if tc.wantScope == domain.ProbeScopeGroup {
				wantGroup = tc.groupID
			}
			workerGot, dueCalls := w.store.(*fakeProbeRuleStore).snapGroup()
			require.Equal(t, 1, dueCalls, "前提：worker 真的查过命中集")
			require.Equal(t, wantGroup, workerGot,
				"列表报 %q，worker 必须收到与之相同的分组实参（nil ⇔ all，非 nil ⇔ group）", tc.wantScope)
		})
	}
}

// TestGetProbeRuleScopeEffectiveAnnotated 钉住**单条**读面也带作用域。
//
// 为什么单条也要测：编辑对话框用的是 GetProbeRule，若只有列表带作用域，
// 用户点「编辑」时那条规则的文案会退回到「分组 #N」——同一个缺陷换个入口复现。
func TestGetProbeRuleScopeEffectiveAnnotated(t *testing.T) {
	svc, fs := newProbeRuleSvc(t)
	const goneID int64 = 43
	deletedAt := time.Now()
	seedSoftDeletedGroup(t, fs, goneID)
	fs.groups[goneID] = &domain.Group{ID: goneID, Name: "gone", PriceMultiplier: 10000, DeletedAt: &deletedAt}
	rule := domain.ProbeRule{
		ID: 7, Revision: 1, GroupID: idPtr(goneID),
		Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
	}
	fs.probeRuleByID = map[int64]domain.ProbeRule{7: rule}

	got, err := svc.GetProbeRule(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, domain.ProbeScopeAll, got.ScopeEffective,
		"单条读面同样必须解析存活：编辑框不能继续写「分组 #N」")
}

// TestListProbeRulesScopeFailsLoudly 钉住「分组存活读不出来」时的处置。
//
// 与 worker 同一立场（见 resolveProbeRuleGroupID 注释）：DB 故障时**不猜**
// 「全部账号」。一次读库抖动就告诉用户「它现在探全部账号」，是**扩大了**他以为的
// 探测范围；列表宁可整页报错——作用域是这一页的主要信息，报错好过报错值。
func TestListProbeRulesScopeFailsLoudly(t *testing.T) {
	svc, fs := newProbeRuleSvc(t)
	liveID := int64(42)
	fs.groups[liveID] = &domain.Group{ID: liveID, Name: "alive", PriceMultiplier: 10000}
	fs.probeRules = []domain.ProbeRule{{
		ID: 7, Revision: 1, GroupID: idPtr(liveID),
		Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true,
	}}
	fs.probeRuleGroupErr = errGroupBoom

	_, err := svc.ListProbeRules(context.Background())
	require.Error(t, err, "分组存活读不出来 ⇒ 不得猜「全部账号」：必须把错误返回给调用方")
	require.ErrorIs(t, err, errGroupBoom)
}

// ptrGroupMap 把值型分组映射转成 fakeStore 需要的指针型（两个 fake 的 groups
// 字段类型不同：service 的 fakeStore 用指针——镜像仓库 memdb 返回值语义；worker
// 的 fakeProbeRuleStore 用值）。测试表只写值型一份，转换集中在这里。
func ptrGroupMap(in map[int64]domain.Group) map[int64]*domain.Group {
	out := make(map[int64]*domain.Group, len(in))
	for id, g := range in {
		c := g
		out[id] = &c
	}
	return out
}
