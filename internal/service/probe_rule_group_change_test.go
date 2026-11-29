// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// probe_rule_group_change_test.go 钉住 **I-1 复审后补的两处**（spec §9.1）。
//
// 一、写入面：存活校验只在「分组**确实变了**」时才做。
//
// 缺陷现场：规则绑定的分组被软删后，probe_rules.group_id 仍是那个 id（FK 只管
// 硬删），而 ListGroups 过滤 deleted_at ⇒ 编辑框的分组下拉里根本没有这个分组。
// 一律要求存活，会让「只想把 interval 从 60 改成 120」也 400，而且用户**没有任何
// 出路**（既改不掉、也选不回来）。因此：
//
//	分组未变化 ⇒ 不校验存活，原样放行（文案也不再谎称「不存在」）
//	分组发生变化 ⇒ 仍要求存活；「行不存在」与「已软删」给两种文案，都是 400
//
// 二、读面：规则测试（RunProbeRuleOnce）必须与巡检命中同一批账号。
//
// 缺陷现场：RunProbeRuleOnce → probeRuleAccountInScope / firstProbeRuleAccount
// 裸传 rule.GroupID ⇒ 软删分组下「测试」按钮只探原组账号，而 worker 已改为探全部
// ⇒ 同一条规则在「测试」与「实际巡检」下命中集不同（I-1 只修了一半）。
//
// 变异判别力见每条用例上方的注释。

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
)

// errGroupBoom 是「分组读不出来」的 DB 故障注入值（非 ErrNotFound）。
var errGroupBoom = errors.New("pool exhausted")

// probeRuleInputFor 造一份合法入参（只关心分组与 interval 的差别）。
func probeRuleInputFor(groupID *int64, intervalS int) ProbeRuleInput {
	return ProbeRuleInput{
		Name: "r", GroupID: groupID, Model: "m", Prompt: "p", IntervalS: intervalS, Enabled: true,
	}
}

// TestProbeRuleUpdateToleratesSoftDeletedGroupWhenUnchanged 是**修 1 的锚点**：
// 分组没被动过 ⇒ 存活校验被豁免 ⇒ 用户能改别的字段。
//
// 变异判别力：把 validateProbeRuleInput 里 `!probeRuleGroupUnchanged(...)` 的
// 整个豁免去掉（恢复「一律校验存活」）⇒ 本用例前三个子用例全红（拿到 400）。
func TestProbeRuleUpdateToleratesSoftDeletedGroupWhenUnchanged(t *testing.T) {
	ctx := context.Background()
	const goneID int64 = 9

	// seedRuleOnSoftDeletedGroup 造「分组已软删、规则仍指着它」的现场。
	seedRuleOnSoftDeletedGroup := func(t *testing.T) (*Service, *fakeStore) {
		t.Helper()
		svc, fs := newProbeRuleSvc(t)
		seedSoftDeletedGroup(t, fs, goneID)
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			7: {ID: 7, Revision: 1, GroupID: idPtr(goneID), Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true},
		}
		return svc, fs
	}

	t.Run("update: 分组未变（只改 interval）⇒ 成功，且分组原样保留", func(t *testing.T) {
		svc, fs := seedRuleOnSoftDeletedGroup(t)

		_, err := svc.UpdateProbeRule(ctx, 7, probeRuleInputFor(idPtr(goneID), 120))
		require.NoError(t, err,
			"用户只想把 interval 从 60 改成 120，分组没动过 ⇒ 不得 400。"+
				"已软删分组不在下拉里，400 会让这条规则**没有出路**")
		require.Equal(t, int64(7), fs.probeRuleUpdateID, "前提：确实走了 update 路径")
		require.NotNil(t, fs.probeRuleUpdated.GroupID, "分组未变 ⇒ 原样保留（不得被静默改写成 NULL）")
		require.Equal(t, goneID, *fs.probeRuleUpdated.GroupID)
		require.Equal(t, 120, fs.probeRuleUpdated.IntervalS, "真正要改的字段必须生效")
	})

	t.Run("update: 前端发 0（= 全部账号）而库里是 NULL ⇒ 视为未变，成功", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			7: {ID: 7, Revision: 1, Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true},
		}
		zero := int64(0)

		_, err := svc.UpdateProbeRule(ctx, 7, probeRuleInputFor(&zero, 120))
		require.NoError(t, err, "0 与 NULL 在存储面同义（「全部账号」），不是一次改绑")
		require.Nil(t, fs.probeRuleUpdated.GroupID)
	})

	t.Run("update: 分组未变但分组行已被硬删 ⇒ 同样放行", func(t *testing.T) {
		// 硬删由 FK ON DELETE SET NULL 置 NULL，只有数据损坏/未及清理才会留下悬空 id；
		// 即便如此也不该让用户连 interval 都改不了（与软删同一条豁免）。
		svc, fs := newProbeRuleSvc(t)
		const danglingID int64 = 77
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			7: {ID: 7, Revision: 1, GroupID: idPtr(danglingID), Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true},
		}

		_, err := svc.UpdateProbeRule(ctx, 7, probeRuleInputFor(idPtr(danglingID), 120))
		require.NoError(t, err, "豁免只与「变没变」有关，与分组行是否还在无关")
		require.Equal(t, danglingID, *fs.probeRuleUpdated.GroupID)
	})

	t.Run("update: **改绑**到已软删分组 ⇒ 仍 400，且文案说「已删除」", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		seedSoftDeletedGroup(t, fs, goneID)
		const otherID int64 = 10
		fs.groups[otherID] = &domain.Group{ID: otherID, Name: "alive", PriceMultiplier: 10000}
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			7: {ID: 7, Revision: 1, GroupID: idPtr(otherID), Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true},
		}

		_, err := svc.UpdateProbeRule(ctx, 7, probeRuleInputFor(idPtr(goneID), 60))
		require.ErrorIs(t, err, ErrInvalidInput,
			"把规则**新绑**到一个界面上不存在的分组仍是「界面说的与行为不符」（spec §9.1）")
		require.Contains(t, err.Error(), "has been deleted",
			"分组行还在、只是 deleted_at 有值 ⇒ 不能说「does not exist」（与事实不符）")
		require.NotContains(t, err.Error(), "does not exist")
		require.Zero(t, fs.probeRuleUpdateID, "校验失败 ⇒ 不得走到 UpdateProbeRule")
	})

	t.Run("update: 改绑到不存在的分组 ⇒ 400，文案说「不存在」", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		const missingID int64 = 88
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			7: {ID: 7, Revision: 1, Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true},
		}

		_, err := svc.UpdateProbeRule(ctx, 7, probeRuleInputFor(idPtr(missingID), 60))
		require.ErrorIs(t, err, ErrInvalidInput)
		require.Contains(t, err.Error(), "does not exist",
			"分组行真的不存在 ⇒ 文案必须是「不存在」")
		require.NotContains(t, err.Error(), "has been deleted")
		require.Zero(t, fs.probeRuleUpdateID)
	})

	t.Run("update: 从已软删分组改绑到存活分组 ⇒ 成功", func(t *testing.T) {
		svc, fs := seedRuleOnSoftDeletedGroup(t)
		const liveID int64 = 11
		fs.groups[liveID] = &domain.Group{ID: liveID, Name: "alive", PriceMultiplier: 10000}

		_, err := svc.UpdateProbeRule(ctx, 7, probeRuleInputFor(idPtr(liveID), 60))
		require.NoError(t, err, "用户把分组改成一个**存在且存活**的组，正是他的出路——必须成功")
		require.Equal(t, liveID, *fs.probeRuleUpdated.GroupID)
	})

	t.Run("update: 规则不存在 ⇒ 404（豁免不得把存在性检查一并放掉）", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)

		_, err := svc.UpdateProbeRule(ctx, 404, probeRuleInputFor(nil, 60))
		require.ErrorIs(t, err, ErrNotFound)
		require.Zero(t, fs.probeRuleUpdateID, "越域/缺失仍是 404，不得落库")
	})

	t.Run("create: 绑已软删分组 ⇒ 仍 400（创建路径没有豁免）", func(t *testing.T) {
		svc, fs := newProbeRuleSvc(t)
		seedSoftDeletedGroup(t, fs, goneID)

		_, err := svc.CreateProbeRule(ctx, probeRuleInputFor(idPtr(goneID), 60))
		require.ErrorIs(t, err, ErrInvalidInput, "创建路径（current == nil）恒不豁免")
		require.Contains(t, err.Error(), "has been deleted")
		require.Zero(t, fs.probeRuleCreated.Name)
	})
}

// TestRunProbeRuleOnceResolvesRuleGroupLiveness 是**修 2 的锚点**：人工「测试」
// 与后台巡检必须命中同一批账号（同一个分组解析）。
//
// 判据落在 DueAndMissing **实际收到什么分组**：测试路径读的是规则行里的
// group_id，若它裸传 rule.GroupID，软删分组的用例就会收到 &id 而不是 nil。
//
// 变异判别力：把 probeRuleAccountInScope / firstProbeRuleAccount 里对
// resolveProbeRuleGroupID 的调用改回裸传 rule.GroupID ⇒ 「已软删 ⇒ nil」两条
// 子用例红，「存活 ⇒ &id」保持绿（它本就传 &id）。
func TestRunProbeRuleOnceResolvesRuleGroupLiveness(t *testing.T) {
	ctx := context.Background()
	const (
		ruleID  int64 = 7
		liveID  int64 = 42
		goneID  int64 = 43
		otherID int64 = 44
	)

	// newRunSvc 造一个「规则存在 + 探测一定会成功」的 service。
	//
	// 两个 fake 各管一半：probeStore 满足探测组装要读的少数方法（其余方法由 nil
	// 嵌入兜底 ⇒ 任何意料之外的写/读立刻 panic），ruleStore 满足规则持久面。
	newRunSvc := func(t *testing.T, groupID *int64) (*Service, *fakeStore) {
		t.Helper()
		tpl := staticProbeTemplate()
		acc := probeAccountFor(tpl)
		prober := &fakeAccountProber{result: domain.ProbeResult{Success: true, OutputPreview: "21"}}
		fs := newFakeStore()
		fs.groups[liveID] = &domain.Group{ID: liveID, Name: "alive", PriceMultiplier: 10000}
		seedSoftDeletedGroup(t, fs, goneID)
		fs.probeRuleByID = map[int64]domain.ProbeRule{
			ruleID: {
				ID: ruleID, Revision: 1, GroupID: groupID,
				Name: "r", Model: "m1", Prompt: "p", ExpectRegex: "^21$",
				IntervalS: 60, Enabled: true,
			},
		}
		fs.probeRuleDueRows = []repository.DueRow{{AccountID: acc.ID, IdentityRevision: 7, RuleRevision: 1}}

		// probeStore 只做「探测组装」那一半，规则面全部转发到 fs。
		probeStore := &probeRuleReadOnlyStore{fakeStore: fs, acc: acc}
		svc := newProbeSvc(probeStore, prober, nil)
		return svc, fs
	}

	t.Run("存活分组 ⇒ 测试路径仍限定该组", func(t *testing.T) {
		svc, fs := newRunSvc(t, idPtr(liveID))

		res, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{})
		require.NoError(t, err)
		require.Equal(t, int64(11), res.AccountID)
		require.NotNil(t, fs.probeRuleDueGroup, "存活分组必须仍然过滤——否则测试按钮会悄悄扩大到全部账号")
		require.Equal(t, liveID, *fs.probeRuleDueGroup)
	})

	t.Run("已软删的分组 ⇒ 测试路径命中全部账号（与 worker 一致）", func(t *testing.T) {
		svc, fs := newRunSvc(t, idPtr(goneID))

		_, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{})
		require.NoError(t, err)
		require.Nil(t, fs.probeRuleDueGroup,
			"软删与硬删是同一业务事件：worker 已退化为「全部账号」，人工测试必须同语义。"+
				"拿到 &id 意味着界面（含测试按钮）说「全部账号」而实际只探该组")
	})

	t.Run("显式指定账号：软删分组下该账号不再「不在命中集」（404 消失）", func(t *testing.T) {
		svc, fs := newRunSvc(t, idPtr(goneID))

		res, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{AccountID: 11})
		require.NoError(t, err, "命中集已退化为全部账号 ⇒ 这个账号就在命中集里")
		require.Equal(t, int64(11), res.AccountID)
		require.Equal(t, 1, fs.probeRuleDueCalls, "前提：命中集判定真的读过规则行（否则 404 消失可能是别的原因）")
		require.Nil(t, fs.probeRuleDueGroup, "退化后的分组实参是 nil（全部账号），不是那个已软删的 id")
	})

	t.Run("分组行已不存在 ⇒ 同样退化为全部账号", func(t *testing.T) {
		svc, fs := newRunSvc(t, idPtr(otherID)) // otherID 没登记进 groups

		_, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{})
		require.NoError(t, err)
		require.Nil(t, fs.probeRuleDueGroup, "分组行缺失 ⇒ 与软删同语义：全部账号")
	})

	t.Run("group_id=0（仅查询面形态）⇒ 传 nil", func(t *testing.T) {
		svc, fs := newRunSvc(t, idPtr(0))

		_, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{})
		require.NoError(t, err)
		require.Nil(t, fs.probeRuleDueGroup,
			"0 在这里被归一成 nil（全部账号），**不是**落到 DueAndMissing 的 =0 分支")
	})

	t.Run("分组读失败（DB 故障）⇒ 返回错误，**不**静默退化为全部账号", func(t *testing.T) {
		svc, fs := newRunSvc(t, idPtr(liveID))
		fs.probeRuleGroupErr = errGroupBoom

		_, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{})
		require.Error(t, err,
			"读不出分组存活状态 ⇒ 不能猜「全部账号」：一次读库抖动就把只探某分组的规则"+
				"扩大到该 owner 名下全部账号（越权探测 + 成本放大）")
		require.ErrorIs(t, err, errGroupBoom)
		require.Zero(t, fs.probeRuleDueCalls, "不猜范围 ⇒ 根本不该发起命中集查询")
	})

	t.Run("worker 与测试路径共用同一份解析（控制组）", func(t *testing.T) {
		// 同一条「已软删分组」的规则，worker 与测试路径必须给出同一个分组实参。
		store := &fakeProbeRuleStore{
			lockOK: true,
			rules:  []domain.ProbeRule{{ID: ruleID, Revision: 1, GroupID: idPtr(goneID), Name: "r", Model: "m", Prompt: "p", IntervalS: 60, Enabled: true}},
			due:    []repository.DueRow{dueRow(11, false)},
			groups: map[int64]domain.Group{goneID: {ID: goneID, DeletedAt: ptrTime(time.Now())}},
		}
		w := newProbeRuleWorker(store, &fakeRuleProber{})
		w.Tick(ctx)
		workerGroup, _ := store.snapGroup()

		svc, fs := newRunSvc(t, idPtr(goneID))
		_, err := svc.RunProbeRuleOnce(ctx, ruleID, ProbeRuleRunInput{})
		require.NoError(t, err)

		require.Nil(t, workerGroup)
		require.Nil(t, fs.probeRuleDueGroup, "同一个分组，两条路径必须收到同一个实参（不复制判断）")
	})
}

// ptrTime 取 time.Time 的地址（分组软删标记）。
func ptrTime(t time.Time) *time.Time { return &t }

// probeRuleReadOnlyStore 把「探测组装要读的几个方法」钉在探测替身上，其余
// （含探测规则持久面）全部转发给内嵌的 fakeStore。
//
// 为什么要这一层：RunProbeRuleOnce 同时走两条面——规则/命中集来自 Store 的
// 规则子面，探测执行来自 GetAccountWithTemplate / GetTemplateExt /
// GetOwnedAccountCredential。直接用 fakeStore 需要把整套仓库 fake 都满足，
// 直接改内嵌会让出界调用变成静默零值；包装一层则两类意外都会立刻显形。
type probeRuleReadOnlyStore struct {
	*fakeStore
	acc *domain.Account
}

// GetAccountWithTemplate 见 AccountStore（只认这一条账号）。
func (s *probeRuleReadOnlyStore) GetAccountWithTemplate(_ context.Context, id int64) (*domain.Account, error) {
	if s.acc == nil || s.acc.ID != id {
		return nil, missingErr(id)
	}
	c := *s.acc
	return &c, nil
}

// GetTemplateExt 见 TemplateStore（static 模板没有 custom 扩展）。
func (s *probeRuleReadOnlyStore) GetTemplateExt(context.Context, int64) (*domain.TemplateExt, error) {
	return nil, fmt.Errorf("%w: template ext missing", repository.ErrNotFound)
}

// GetOwnedAccountCredential 见 AccountStore（static key 走账号自身的 UpstreamKey）。
func (s *probeRuleReadOnlyStore) GetOwnedAccountCredential(context.Context, int64) (*domain.AccountCredential, error) {
	return nil, fmt.Errorf("%w: account ext missing", repository.ErrNotFound)
}
